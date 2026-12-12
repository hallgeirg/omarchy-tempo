package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const (
	workweekFeedSchema        = "workweek-attribution-feed/1"
	startsideContextSchema    = "startside-attribution-context/1"
	tempoAttributionSchema    = "attribution-report/1"
	defaultStartsideURL       = "http://127.0.0.1:7979"
	defaultTempoHourlyCostNok = 1450.0
	calendarAdjacentWindowMs  = 15 * 60 * 1000
)

var (
	tempoSensitiveHosts = []string{
		"gmail.com", "mail.google.com", "chat.google.com", "chatgpt.com", "claude.ai",
		"outlook.live.com", "outlook.office.com", "outlook.office365.com",
		"teams.microsoft.com", "slack.com", "discord.com", "web.whatsapp.com",
		"messenger.com", "proton.me", "protonmail.com", "mail.yahoo.com",
	}
	tempoSensitiveWords = []string{
		"login", "log-in", "sign-in", "signin", "bankid", "nettbank",
		"password", "payment", "checkout", "account", "auth", "oauth", "sso", "betaling",
	}
	tempoDeniedApps = []string{
		"com.1password", "com.agilebits", "com.bitwarden", "com.apple.keychainaccess",
		"com.apple.passwords", "1password", "bitwarden", "keepassxc", "org.keepassxc",
		"com.apple.mobilesms", "net.whatsapp", "desktop.whatsapp", "whatsapp",
		"org.whispersystems.signal-desktop", "signal", "ru.keepcoder.telegram",
		"com.tdesktop.telegram", "telegram", "org.telegram",
		"com.apple.systempreferences", "com.apple.systemsettings",
		"com.apple.loginwindow", "com.apple.screensaver",
		"no.makemore.workweek.prototype", "workweek-discovery", "workweek discovery",
	}
)

// WorkweekFeed mirrors workweek-discovery's workweek-attribution-feed/1 contract.
type WorkweekFeed struct {
	Schema              string             `json:"schema"`
	Revision            uint64             `json:"revision"`
	ExportedAtMs        int64              `json:"exportedAtMs"`
	PeriodID            string             `json:"periodId,omitempty"`
	TimeZone            string             `json:"timeZone"`
	ParticipantApproved bool               `json:"participantApproved"`
	LocalOnly           bool               `json:"localOnly"`
	Intervals           []WorkweekInterval `json:"intervals"`
}

// WorkweekInterval is a privacy-filtered interval from workweek-discovery (ADR 0007 compliant).
type WorkweekInterval struct {
	ID              string `json:"id"`
	StartMs         int64  `json:"startMs"`
	EndMs           int64  `json:"endMs"`
	DurationMs      int64  `json:"durationMs,omitempty"`
	DurationSeconds int64  `json:"durationSeconds"`
	Category        string `json:"category"`
	Label           string `json:"label"`
	Source          string `json:"source"`
	App             string `json:"app,omitempty"`
	BrowserHost     string `json:"browserHost,omitempty"`
	HostRedacted    bool   `json:"hostRedacted,omitempty"`
	Overlapped      bool   `json:"overlapped,omitempty"`
}

// StartsideContext mirrors startside's GET /api/attribution/context contract.
type StartsideContext struct {
	Schema        string             `json:"schema"`
	GeneratedAt   string             `json:"generatedAt"`
	Currency      string             `json:"currency"`
	HourlyCostNok float64            `json:"hourlyCostNok"`
	Clients       []StartsideClient  `json:"clients"`
	Meetings      []StartsideMeeting `json:"meetings"`
}

type StartsideClient struct {
	ClientKey     string   `json:"clientKey"`
	Company       string   `json:"company"`
	CompanyID     string   `json:"companyId,omitempty"`
	CompanyDomain string   `json:"companyDomain,omitempty"`
	Domains       []string `json:"domains,omitempty"`
	DealID        string   `json:"dealId,omitempty"`
	DealName      string   `json:"dealName,omitempty"`
	Stage         string   `json:"stage,omitempty"`
	DealCount     int      `json:"dealCount,omitempty"`
	AmountNok     float64  `json:"amountNok"`
	Keywords      []string `json:"keywords,omitempty"`
}

type StartsideMeeting struct {
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Company         string   `json:"company,omitempty"`
	CompanyID       string   `json:"companyId,omitempty"`
	ClientKey       string   `json:"clientKey,omitempty"`
	Kind            string   `json:"kind,omitempty"`
	Start           string   `json:"start"`
	End             string   `json:"end"`
	AttendeeDomains []string `json:"attendeeDomains,omitempty"`
	Internal        bool     `json:"internal"`
	Cancelled       bool     `json:"cancelled"`
}

// LocalActivitySample is written by `tempo track` into ~/.cache/omarchy-tempo/activity-log.jsonl.
type LocalActivitySample struct {
	Start        time.Time `json:"start"`
	End          time.Time `json:"end"`
	App          string    `json:"app,omitempty"`
	BrowserHost  string    `json:"browserHost,omitempty"`
	HostRedacted bool      `json:"hostRedacted,omitempty"`
	Label        string    `json:"label,omitempty"`
	Category     string    `json:"category,omitempty"`
}

// AttributionClientEntry matches startside's POST /api/attribution/ingest client schema.
type AttributionClientEntry struct {
	ClientKey              string           `json:"clientKey"`
	Company                string           `json:"company"`
	DealID                 string           `json:"dealId,omitempty"`
	DealName               string           `json:"dealName,omitempty"`
	Stage                  string           `json:"stage,omitempty"`
	DealCount              int              `json:"dealCount,omitempty"`
	DealAmountNok          float64          `json:"dealAmountNok,omitempty"`
	AttributedSecs         int64            `json:"attributedSeconds"`
	MeetingSecs            int64            `json:"meetingSeconds"`
	DeepWorkSecs           int64            `json:"deepWorkSeconds"`
	TogglSecs              int64            `json:"togglSeconds"`
	AutoSecs               int64            `json:"autoSeconds"`
	SourceBreakdown        map[string]int64 `json:"sourceBreakdown,omitempty"`
	EffectiveHourlyRateNok float64          `json:"effectiveHourlyRateNok,omitempty"`
	EstimatedCostNok       float64          `json:"estimatedCostNok,omitempty"`
	EstimatedMarginNok     float64          `json:"estimatedMarginNok,omitempty"`
	MarginPct              float64          `json:"marginPct,omitempty"`
	MarginHealth           string           `json:"marginHealth,omitempty"`
	Confidence             string           `json:"confidence,omitempty"`
	Reasons                []string         `json:"reasons,omitempty"`
}

type AttributionUnattributedBucket struct {
	Label   string `json:"label"`
	App     string `json:"app,omitempty"`
	Host    string `json:"host,omitempty"`
	Source  string `json:"source,omitempty"`
	Seconds int64  `json:"seconds"`
	Reason  string `json:"reason"`
}

// AttributionReport is persisted locally by Tempo and pushed to Startside POST /api/attribution/ingest.
type AttributionReport struct {
	Schema                  string                          `json:"schema"`
	GeneratedAt             string                          `json:"generatedAt"`
	WindowStart             string                          `json:"windowStart,omitempty"`
	WindowEnd               string                          `json:"windowEnd,omitempty"`
	Producer                string                          `json:"producer"`
	Sources                 []string                        `json:"sources"`
	WorkweekRevision        uint64                          `json:"workweekRevision,omitempty"`
	WorkweekApproved        bool                            `json:"workweekApproved,omitempty"`
	WorkweekFeedStatus      string                          `json:"workweekFeedStatus,omitempty"`
	HourlyCostNok           float64                         `json:"hourlyCostNok"`
	TotalSecs               int64                           `json:"totalSeconds"`
	AttributedSecs          int64                           `json:"attributedSeconds"`
	AutoAttributedSecs      int64                           `json:"autoAttributedSeconds"`
	ManualTogglSecs         int64                           `json:"manualTogglSeconds"`
	InternalSecs            int64                           `json:"internalSeconds"`
	IdleSecs                int64                           `json:"idleSeconds"`
	UnattributedSecs        int64                           `json:"unattributedSeconds"`
	AttributionCoveragePct  float64                         `json:"attributionCoveragePct"`
	ZeroManualTimerPct      float64                         `json:"zeroManualTimerPct"`
	TotalDealValueNok       float64                         `json:"totalDealValueNok"`
	TotalEstimatedCostNok   float64                         `json:"totalEstimatedCostNok"`
	TotalEstimatedMarginNok float64                         `json:"totalEstimatedMarginNok"`
	BlendedEffectiveRateNok float64                         `json:"blendedEffectiveRateNok"`
	BlendedMarginPct        float64                         `json:"blendedMarginPct"`
	Clients                 []AttributionClientEntry        `json:"clients"`
	Unattributed            []AttributionUnattributedBucket `json:"unattributed"`
}

type activitySegment struct {
	startMs      int64
	endMs        int64
	priority     int
	source       string
	category     string
	label        string
	app          string
	browserHost  string
	hostRedacted bool
	togglProject string
	togglClient  string
	isManual     bool
}

type parsedMeeting struct {
	meeting StartsideMeeting
	startMs int64
	endMs   int64
}

func isSensitiveHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, denied := range tempoSensitiveHosts {
		if h == denied || strings.HasSuffix(h, "."+denied) {
			return true
		}
	}
	for _, w := range tempoSensitiveWords {
		if strings.Contains(h, w) {
			return true
		}
	}
	return false
}

func isDeniedPrivacyApp(app string) bool {
	a := strings.ToLower(strings.TrimSpace(app))
	if a == "" {
		return false
	}
	for _, p := range tempoDeniedApps {
		if strings.HasPrefix(a, p) {
			return true
		}
	}
	return false
}

func normalizeHost(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "www.")
	s = strings.Trim(s, ".")
	if !strings.Contains(s, ".") || strings.ContainsAny(s, " \t\n") {
		return ""
	}
	return s
}

func hostMatchesDomain(host, domain string) bool {
	if host == "" || domain == "" {
		return false
	}
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func containsWordBoundary(haystack, needle string) bool {
	h := strings.ToLower(haystack)
	n := strings.ToLower(strings.TrimSpace(needle))
	if len(n) < 3 || !strings.Contains(h, n) {
		return false
	}
	idx := 0
	for {
		pos := strings.Index(h[idx:], n)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(n)
		leftOK := start == 0 || !isWordChar(h[start-1])
		rightOK := end == len(h) || !isWordChar(h[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// validateLoopbackURL ensures local activity observations are only exchanged with
// a local loopback Startside server, never exfiltrated to remote hosts.
func validateLoopbackURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid Startside URL: %w", err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("Startside URL must use loopback http://, got %q", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("Startside URL must not contain credentials")
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return u, nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("Startside URL must target loopback (127.0.0.1, ::1, or localhost), got %q", host)
	}
	return u, nil
}

func loopbackHTTPClient(base *http.Client) *http.Client {
	c := &http.Client{Timeout: 8 * time.Second}
	if base != nil {
		cp := *base
		c = &cp
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are disabled for local attribution transport")
	}
	return c
}

func defaultWorkweekFeedPath() string {
	if p := strings.TrimSpace(os.Getenv("WORKWEEK_ATTRIBUTION_FEED")); p != "" {
		return p
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "workweek-discovery", "attribution-feed.json")
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".cache", "workweek-discovery", "attribution-feed.json")
}

func defaultStartsideBaseURL() string {
	if u := strings.TrimSpace(os.Getenv("STARTSIDE_URL")); u != "" {
		return strings.TrimRight(u, "/")
	}
	return defaultStartsideURL
}

func (s Store) activityLogPath() string {
	return filepath.Join(s.Cache, "activity-log.jsonl")
}

func (s Store) attributionCachePath() string {
	return filepath.Join(s.Cache, "attribution.json")
}

func (s Store) cachedAttribution() (AttributionReport, bool) {
	var rep AttributionReport
	if err := readJSON(s.attributionCachePath(), &rep); err != nil || rep.Schema != tempoAttributionSchema {
		return AttributionReport{}, false
	}
	return rep, true
}

// appendLocalActivity records a privacy-filtered local activity sample (0600).
func (s Store) appendLocalActivity(sample LocalActivitySample) (LocalActivitySample, error) {
	if !sample.End.After(sample.Start) {
		return sample, errors.New("activity end must be after start")
	}
	if isDeniedPrivacyApp(sample.App) {
		sample.App = ""
		sample.BrowserHost = ""
		sample.Label = "Private app"
		sample.HostRedacted = true
	} else if host := normalizeHost(sample.BrowserHost); host != "" {
		if isSensitiveHost(host) {
			sample.BrowserHost = ""
			sample.Label = "Redacted browser activity"
			sample.HostRedacted = true
		} else {
			sample.BrowserHost = host
		}
	} else {
		sample.BrowserHost = ""
	}
	if strings.TrimSpace(sample.Category) == "" {
		sample.Category = "Unclassified"
	}
	if err := os.MkdirAll(s.Cache, 0o700); err != nil {
		return sample, err
	}
	b, err := json.Marshal(sample)
	if err != nil {
		return sample, err
	}
	f, err := os.OpenFile(s.activityLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return sample, err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return sample, err
	}
	return sample, f.Sync()
}

func (s Store) readLocalActivities() []LocalActivitySample {
	f, err := os.Open(s.activityLogPath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []LocalActivitySample
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var item LocalActivitySample
		if json.Unmarshal([]byte(line), &item) == nil && item.End.After(item.Start) {
			out = append(out, item)
		}
	}
	return out
}

func loadWorkweekFeed(path string) (*WorkweekFeed, string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, "missing", nil
	}
	var feed WorkweekFeed
	if err := readJSON(path, &feed); err != nil {
		if os.IsNotExist(err) {
			return nil, "missing", nil
		}
		return nil, "error", err
	}
	if feed.Schema != workweekFeedSchema {
		return nil, "error", fmt.Errorf("unexpected workweek feed schema %q", feed.Schema)
	}
	return &feed, "loaded", nil
}

func fetchStartsideContext(baseURL string, hc *http.Client) (*StartsideContext, error) {
	u, err := validateLoopbackURL(strings.TrimRight(baseURL, "/") + "/api/attribution/context")
	if err != nil {
		return nil, err
	}
	client := loopbackHTTPClient(hc)
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("startside context returned HTTP %d", res.StatusCode)
	}
	var ctx StartsideContext
	if err := json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&ctx); err != nil {
		return nil, err
	}
	if ctx.Schema != startsideContextSchema {
		return nil, fmt.Errorf("unexpected startside context schema %q", ctx.Schema)
	}
	return &ctx, nil
}

func loadStartsideContextFile(path string) (*StartsideContext, error) {
	var ctx StartsideContext
	if err := readJSON(path, &ctx); err != nil {
		return nil, err
	}
	if ctx.Schema != startsideContextSchema {
		return nil, fmt.Errorf("unexpected startside context schema %q", ctx.Schema)
	}
	return &ctx, nil
}

// reportIdempotencyKey hashes the entire meaningful report payload (excluding GeneratedAt)
// so any change to client attributions, unattributed labels, or provenance yields a fresh key.
func reportIdempotencyKey(rep AttributionReport) string {
	copyRep := rep
	copyRep.GeneratedAt = ""
	b, _ := json.Marshal(copyRep)
	sum := sha256.Sum256(b)
	return "tempo-" + hex.EncodeToString(sum[:])[:24]
}

func pushAttributionReport(baseURL string, rep AttributionReport, hc *http.Client) (bool, error) {
	u, err := validateLoopbackURL(strings.TrimRight(baseURL, "/") + "/api/attribution/ingest")
	if err != nil {
		return false, err
	}
	client := loopbackHTTPClient(hc)
	body, err := json.Marshal(rep)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", reportIdempotencyKey(rep))
	res, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return false, fmt.Errorf("startside ingest returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	var ack struct {
		Deduplicated bool `json:"deduplicated"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&ack)
	return ack.Deduplicated, nil
}

func tempoRound1(v float64) float64 { return math.Round(v*10) / 10 }
func tempoRound2(v float64) float64 { return math.Round(v*100) / 100 }
func tempoRoundMsToSecs(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return (ms + 500) / 1000
}

// apportionMsToSecs converts millisecond buckets into integer seconds using the
// largest-remainder (Hamilton) method so the sum of buckets equals round(sum(ms))
// exactly, preventing independent-rounding inflation across split intervals.
func apportionMsToSecs(msByKey map[string]int64) map[string]int64 {
	type item struct {
		key string
		rem int64
	}
	var totalMs, sumFloor int64
	out := make(map[string]int64, len(msByKey))
	items := make([]item, 0, len(msByKey))
	for k, ms := range msByKey {
		if ms <= 0 {
			continue
		}
		totalMs += ms
		fl := ms / 1000
		out[k] = fl
		sumFloor += fl
		items = append(items, item{key: k, rem: ms % 1000})
	}
	target := tempoRoundMsToSecs(totalMs)
	leftover := target - sumFloor
	sort.Slice(items, func(i, j int) bool {
		if items[i].rem != items[j].rem {
			return items[i].rem > items[j].rem
		}
		return items[i].key < items[j].key
	})
	for i := int64(0); i < leftover && int(i) < len(items); i++ {
		out[items[i].key]++
	}
	return out
}

func tempoMarginHealth(dealAmountNok, marginPct float64) string {
	if dealAmountNok <= 0 {
		return "unpriced"
	}
	if marginPct >= 50 {
		return "healthy"
	}
	if marginPct >= 25 {
		return "watch"
	}
	return "at_risk"
}

func confidenceRank(c string) int {
	switch c {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

// ComputeAttribution reconciles workweek-discovery intervals, local Go activity samples,
// optional Toggl cached entries, and Startside calendar/deal context onto a single
// non-overlapping millisecond timeline with zero double-counting and zero manual Toggl timers.
func ComputeAttribution(
	feed *WorkweekFeed,
	localSamples []LocalActivitySample,
	toggl Snapshot,
	ctx *StartsideContext,
	hourlyCostOverride float64,
	now time.Time,
) AttributionReport {
	hourlyCost := defaultTempoHourlyCostNok
	if ctx != nil && ctx.HourlyCostNok > 0 {
		hourlyCost = ctx.HourlyCostNok
	}
	if hourlyCostOverride > 0 {
		hourlyCost = hourlyCostOverride
	}

	nowMs := now.UnixMilli()

	var clients []StartsideClient
	clientByKey := map[string]StartsideClient{}
	var meetings []parsedMeeting
	if ctx != nil {
		clients = ctx.Clients
		for _, c := range clients {
			clientByKey[c.ClientKey] = c
		}
		for _, m := range ctx.Meetings {
			if m.Cancelled {
				continue
			}
			st, err1 := time.Parse(time.RFC3339, m.Start)
			en, err2 := time.Parse(time.RFC3339, m.End)
			if err1 != nil || err2 != nil || !en.After(st) {
				continue
			}
			sMs := st.UnixMilli()
			eMs := en.UnixMilli()
			// Never treat future scheduled meetings as completed work; clip in-progress meetings at now.
			if sMs >= nowMs {
				continue
			}
			if eMs > nowMs {
				eMs = nowMs
			}
			if eMs <= sMs {
				continue
			}
			meetings = append(meetings, parsedMeeting{meeting: m, startMs: sMs, endMs: eMs})
		}
	}

	var segments []activitySegment
	sourceSet := map[string]bool{}
	addSource := func(name string) { sourceSet[name] = true }

	feedStatus := "missing"
	var wwRev uint64
	var wwApproved bool
	if feed != nil {
		feedStatus = "loaded"
		wwRev = feed.Revision
		wwApproved = feed.ParticipantApproved
		for _, iv := range feed.Intervals {
			st := iv.StartMs
			en := iv.EndMs
			if en > nowMs {
				en = nowMs
			}
			if en <= st {
				continue
			}
			src := "workweek_observed"
			prio := 2
			if iv.Source == "reported" {
				src = "workweek_reported"
				prio = 1
			}
			if iv.Category == "Idle" {
				// Observed idle outranks synthetic calendar_inferred (prio 6) so explicit
				// inactivity never bills a client via calendar fallback.
				prio = 5
			}
			host := normalizeHost(iv.BrowserHost)
			redacted := iv.HostRedacted
			app := iv.App
			label := iv.Label
			if isDeniedPrivacyApp(app) {
				app = ""
				host = ""
				label = "Private app"
				redacted = true
			} else if isSensitiveHost(host) {
				host = ""
				label = "Redacted browser activity"
				redacted = true
			}
			addSource(src)
			segments = append(segments, activitySegment{
				startMs:      st,
				endMs:        en,
				priority:     prio,
				source:       src,
				category:     iv.Category,
				label:        label,
				app:          app,
				browserHost:  host,
				hostRedacted: redacted,
			})
		}
	}

	for _, ls := range localSamples {
		st := ls.Start.UnixMilli()
		en := ls.End.UnixMilli()
		if en > nowMs {
			en = nowMs
		}
		if en <= st {
			continue
		}
		prio := 3
		if ls.Category == "Idle" {
			prio = 5
		}
		host := normalizeHost(ls.BrowserHost)
		redacted := ls.HostRedacted
		app := ls.App
		label := ls.Label
		if isDeniedPrivacyApp(app) {
			app = ""
			host = ""
			label = "Private app"
			redacted = true
		} else if isSensitiveHost(host) {
			host = ""
			label = "Redacted browser activity"
			redacted = true
		}
		addSource("tempo_activity")
		segments = append(segments, activitySegment{
			startMs:      st,
			endMs:        en,
			priority:     prio,
			source:       "tempo_activity",
			category:     ls.Category,
			label:        label,
			app:          app,
			browserHost:  host,
			hostRedacted: redacted,
		})
	}

	projectByID := map[int64]Named{}
	for _, p := range toggl.Projects {
		projectByID[p.ID] = p
	}
	for _, en := range toggl.Entries {
		dur := elapsed(en, now)
		if dur <= 0 {
			continue
		}
		st := en.Start.UnixMilli()
		stop := st + dur*1000
		if stop > nowMs {
			stop = nowMs
		}
		if stop <= st {
			continue
		}
		var projName, clientName string
		if en.Project != nil {
			if p, ok := projectByID[*en.Project]; ok {
				projName = p.Name
				clientName = p.ClientName
			}
		}
		addSource("toggl_cached")
		segments = append(segments, activitySegment{
			startMs:      st,
			endMs:        stop,
			priority:     4,
			source:       "toggl_cached",
			category:     "DeepWork",
			label:        en.Description,
			togglProject: projName,
			togglClient:  clientName,
			isManual:     true,
		})
	}

	for _, pm := range meetings {
		addSource("calendar_inferred")
		segments = append(segments, activitySegment{
			startMs:  pm.startMs,
			endMs:    pm.endMs,
			priority: 6,
			source:   "calendar_inferred",
			category: "Meetings",
			label:    pm.meeting.Title,
		})
	}

	// Collect all millisecond boundaries, including bounded ±15m calendar proximity boundaries
	// so adjacent attribution never leaks onto an entire multi-hour interval.
	boundMap := map[int64]bool{}
	for _, seg := range segments {
		boundMap[seg.startMs] = true
		boundMap[seg.endMs] = true
	}
	for _, pm := range meetings {
		if pm.meeting.Internal {
			continue
		}
		if pre := pm.startMs - calendarAdjacentWindowMs; pre > 0 {
			boundMap[pre] = true
		}
		if post := pm.endMs + calendarAdjacentWindowMs; post <= nowMs {
			boundMap[post] = true
		}
	}
	bounds := make([]int64, 0, len(boundMap))
	for b := range boundMap {
		bounds = append(bounds, b)
	}
	sort.Slice(bounds, func(i, j int) bool { return bounds[i] < bounds[j] })

	matchClientByDomain := func(host string) (StartsideClient, bool) {
		if host == "" {
			return StartsideClient{}, false
		}
		for _, c := range clients {
			if hostMatchesDomain(host, c.CompanyDomain) {
				return c, true
			}
			for _, d := range c.Domains {
				if hostMatchesDomain(host, d) {
					return c, true
				}
			}
		}
		return StartsideClient{}, false
	}

	matchMeetingClient := func(m StartsideMeeting) (StartsideClient, bool) {
		if m.Internal {
			return StartsideClient{}, false
		}
		if m.ClientKey != "" {
			if c, ok := clientByKey[m.ClientKey]; ok {
				return c, true
			}
			return StartsideClient{ClientKey: m.ClientKey, Company: m.Company}, true
		}
		for _, dom := range m.AttendeeDomains {
			if c, ok := matchClientByDomain(dom); ok {
				return c, true
			}
		}
		for _, c := range clients {
			for _, kw := range c.Keywords {
				if containsWordBoundary(m.Title, kw) {
					return c, true
				}
			}
		}
		return StartsideClient{}, false
	}

	matchByKeywords := func(text string) (StartsideClient, string, bool) {
		if strings.TrimSpace(text) == "" {
			return StartsideClient{}, "", false
		}
		bestLen := 0
		var bestClient StartsideClient
		var bestKW string
		for _, c := range clients {
			for _, kw := range c.Keywords {
				if len(kw) > bestLen && containsWordBoundary(text, kw) {
					bestLen = len(kw)
					bestClient = c
					bestKW = kw
				}
			}
		}
		if bestLen > 0 {
			return bestClient, bestKW, true
		}
		return StartsideClient{}, "", false
	}

	type clientAccum struct {
		entry      AttributionClientEntry
		totalMs    int64
		meetingMs  int64
		deepWorkMs int64
		togglMs    int64
		autoMs     int64
		sourceMs   map[string]int64
		reasonSet  map[string]bool
	}
	clientAccums := map[string]*clientAccum{}
	type unattrAccum struct {
		bucket AttributionUnattributedBucket
		ms     int64
	}
	unattrMap := map[string]*unattrAccum{}
	var internalMs, idleMs, unattrMs int64
	var minStartMs, maxEndMs int64

	recordClient := func(c StartsideClient, durMs int64, isMeeting, isManual bool, source, conf, reason string) {
		acc, ok := clientAccums[c.ClientKey]
		if !ok {
			company := c.Company
			if company == "" {
				company = c.ClientKey
			}
			acc = &clientAccum{
				entry: AttributionClientEntry{
					ClientKey:     c.ClientKey,
					Company:       company,
					DealID:        c.DealID,
					DealName:      c.DealName,
					Stage:         c.Stage,
					DealCount:     c.DealCount,
					DealAmountNok: c.AmountNok,
					Confidence:    conf,
				},
				sourceMs:  map[string]int64{},
				reasonSet: map[string]bool{},
			}
			clientAccums[c.ClientKey] = acc
		}
		acc.totalMs += durMs
		if isMeeting {
			acc.meetingMs += durMs
		} else {
			acc.deepWorkMs += durMs
		}
		if isManual {
			acc.togglMs += durMs
		} else {
			acc.autoMs += durMs
		}
		acc.sourceMs[source] += durMs
		if confidenceRank(conf) > confidenceRank(acc.entry.Confidence) {
			acc.entry.Confidence = conf
		}
		if reason != "" && !acc.reasonSet[reason] && len(acc.entry.Reasons) < 6 {
			acc.reasonSet[reason] = true
			acc.entry.Reasons = append(acc.entry.Reasons, reason)
		}
	}

	recordUnattr := func(label, app, host, source, reason string, durMs int64) {
		unattrMs += durMs
		if strings.TrimSpace(label) == "" {
			label = "Unattributed activity"
		}
		key := label + "|" + app + "|" + host + "|" + reason
		b, ok := unattrMap[key]
		if !ok {
			b = &unattrAccum{
				bucket: AttributionUnattributedBucket{
					Label:  label,
					App:    app,
					Host:   host,
					Source: source,
					Reason: reason,
				},
			}
			unattrMap[key] = b
		}
		b.ms += durMs
	}

	for i := 0; i+1 < len(bounds); i++ {
		t0, t1 := bounds[i], bounds[i+1]
		durMs := t1 - t0
		if durMs <= 0 {
			continue
		}
		var active []activitySegment
		for _, seg := range segments {
			if seg.startMs <= t0 && seg.endMs >= t1 {
				active = append(active, seg)
			}
		}
		if len(active) == 0 {
			continue
		}
		if minStartMs == 0 || t0 < minStartMs {
			minStartMs = t0
		}
		if t1 > maxEndMs {
			maxEndMs = t1
		}

		sort.SliceStable(active, func(a, b int) bool {
			if active[a].priority != active[b].priority {
				return active[a].priority < active[b].priority
			}
			return active[a].startMs < active[b].startMs
		})
		primary := active[0]

		// If ANY overlapping active segment is redacted private activity (password manager,
		// sensitive host), keep the slice unattributed regardless of higher-priority segments
		// (e.g. a reported interval or scheduled customer meeting).
		var redactedSeg *activitySegment
		for idx := range active {
			if active[idx].hostRedacted {
				redactedSeg = &active[idx]
				break
			}
		}
		if redactedSeg != nil {
			recordUnattr(redactedSeg.label, "", "", redactedSeg.source, "redacted_private_context", durMs)
			continue
		}

		if primary.category == "Idle" {
			idleMs += durMs
			continue
		}

		// Reconcile overlapping non-cancelled calendar meetings deterministically:
		// matched client meeting > internal meeting > unmatched meeting, then earliest start, then ID
		// (matches Startside's calendar baseline tie-breaker).
		var overlapMeeting *parsedMeeting
		bestRank := 99
		for idx := range meetings {
			m := &meetings[idx]
			if m.startMs <= t0 && m.endMs >= t1 {
				rank := 2
				if m.meeting.Internal {
					rank = 1
				} else if _, ok := matchMeetingClient(m.meeting); ok {
					rank = 0
				}
				if overlapMeeting == nil || rank < bestRank ||
					(rank == bestRank && (m.startMs < overlapMeeting.startMs || (m.startMs == overlapMeeting.startMs && m.meeting.ID < overlapMeeting.meeting.ID))) {
					overlapMeeting = m
					bestRank = rank
				}
			}
		}

		// 1. Exact non-sensitive browser host / company domain match.
		if primary.browserHost != "" {
			if c, ok := matchClientByDomain(primary.browserHost); ok {
				isMtg := primary.category == "Meetings"
				conf := "high"
				reason := "domain:" + primary.browserHost
				if overlapMeeting != nil {
					if mc, ok := matchMeetingClient(overlapMeeting.meeting); ok {
						if mc.ClientKey == c.ClientKey {
							isMtg = true
						} else {
							// Conflicting evidence: browsing client A during client B's meeting.
							isMtg = false
							conf = "low"
							reason = "domain:" + primary.browserHost + " (conflict:calendar:" + overlapMeeting.meeting.Title + ")"
						}
					}
				}
				recordClient(c, durMs, isMtg, primary.isManual, primary.source, conf, reason)
				continue
			}
		}

		// 2. Overlapping non-cancelled calendar meeting.
		if overlapMeeting != nil {
			if overlapMeeting.meeting.Internal {
				internalMs += durMs
				continue
			}
			if c, ok := matchMeetingClient(overlapMeeting.meeting); ok {
				conf := "medium"
				if primary.source != "calendar_inferred" {
					conf = "high"
				}
				recordClient(c, durMs, true, primary.isManual, primary.source, conf, "calendar:"+overlapMeeting.meeting.Title)
				continue
			}
		}

		// 3. Toggl project / client match (optional cached fallback).
		if primary.isManual {
			hay := strings.TrimSpace(primary.togglClient + " " + primary.togglProject + " " + primary.label)
			if c, kw, ok := matchByKeywords(hay); ok {
				recordClient(c, durMs, false, true, primary.source, "high", "toggl:"+kw)
				continue
			}
		}

		// 4. Company/deal keyword match in non-redacted label.
		if c, kw, ok := matchByKeywords(primary.label); ok {
			isMtg := primary.category == "Meetings"
			recordClient(c, durMs, isMtg, primary.isManual, primary.source, "medium", "keyword:"+kw)
			continue
		}

		// 5. Bounded adjacent calendar proximity (±15m) for Preparation/Follow-up/Meetings.
		// Only matches when unambiguous (a single nearest client within 15m).
		if primary.category == "Preparation" || primary.category == "Follow-up" || primary.category == "Meetings" {
			var bestClient *StartsideClient
			var bestTitle string
			bestDist := int64(calendarAdjacentWindowMs + 1)
			ambiguous := false
			for idx := range meetings {
				m := meetings[idx]
				if m.meeting.Internal {
					continue
				}
				var dist int64 = -1
				if t1 <= m.startMs && (m.startMs-t1) <= calendarAdjacentWindowMs && (m.startMs-t0) <= calendarAdjacentWindowMs {
					dist = m.startMs - t1
				} else if t0 >= m.endMs && (t0-m.endMs) <= calendarAdjacentWindowMs && (t1-m.endMs) <= calendarAdjacentWindowMs {
					dist = t0 - m.endMs
				}
				if dist < 0 {
					continue
				}
				c, ok := matchMeetingClient(m.meeting)
				if !ok {
					continue
				}
				if bestClient == nil || dist < bestDist {
					copyC := c
					bestClient = &copyC
					bestTitle = m.meeting.Title
					bestDist = dist
					ambiguous = false
				} else if dist == bestDist && bestClient.ClientKey != c.ClientKey {
					ambiguous = true
				}
			}
			if bestClient != nil && !ambiguous {
				recordClient(*bestClient, durMs, false, primary.isManual, primary.source, "low", "calendar_adjacent:"+bestTitle)
				continue
			}
		}

		// 6. Honest unattributed bucket.
		recordUnattr(primary.label, primary.app, primary.browserHost, primary.source, "no_client_match", durMs)
	}

	// Apportion all top-level millisecond buckets jointly via largest-remainder so
	// sum(clients) + sum(unattributed) + internal + idle == round(total covered ms).
	allBucketMs := map[string]int64{}
	for key, acc := range clientAccums {
		if acc.totalMs > 0 {
			allBucketMs["c:"+key] = acc.totalMs
		}
	}
	for key, u := range unattrMap {
		if u.ms > 0 {
			allBucketMs["u:"+key] = u.ms
		}
	}
	if internalMs > 0 {
		allBucketMs["sys:internal"] = internalMs
	}
	if idleMs > 0 {
		allBucketMs["sys:idle"] = idleMs
	}
	apportioned := apportionMsToSecs(allBucketMs)

	outClients := make([]AttributionClientEntry, 0, len(clientAccums))
	var attributedSecs, autoSecs, manualSecs int64
	var totalDealValue, totalPricedCost, pricedHours float64

	for key, acc := range clientAccums {
		totalSecs := apportioned["c:"+key]
		if totalSecs <= 0 {
			continue
		}
		// Reconcile rounded sub-breakdowns so AutoSecs+TogglSecs == AttributedSecs and
		// MeetingSecs+DeepWorkSecs == AttributedSecs and sum(SourceBreakdown) == AttributedSecs.
		togglSecs := min(totalSecs, tempoRoundMsToSecs(acc.togglMs))
		aSecs := totalSecs - togglSecs
		mtgSecs := min(totalSecs, tempoRoundMsToSecs(acc.meetingMs))
		dwSecs := totalSecs - mtgSecs

		srcBreakdown := map[string]int64{}
		type srcKV struct {
			k  string
			ms int64
		}
		var skvs []srcKV
		for k, ms := range acc.sourceMs {
			skvs = append(skvs, srcKV{k: k, ms: ms})
		}
		sort.Slice(skvs, func(i, j int) bool {
			if skvs[i].ms != skvs[j].ms {
				return skvs[i].ms > skvs[j].ms
			}
			return skvs[i].k < skvs[j].k
		})
		var sumSrc int64
		for idx, kv := range skvs {
			if idx == len(skvs)-1 {
				rem := totalSecs - sumSrc
				if rem > 0 {
					srcBreakdown[kv.k] = rem
					sumSrc += rem
				}
			} else {
				s := min(totalSecs-sumSrc, tempoRoundMsToSecs(kv.ms))
				if s > 0 {
					srcBreakdown[kv.k] = s
					sumSrc += s
				}
			}
		}
		if sumSrc < totalSecs && len(skvs) > 0 {
			srcBreakdown[skvs[0].k] += totalSecs - sumSrc
		}

		e := acc.entry
		e.AttributedSecs = totalSecs
		e.AutoSecs = aSecs
		e.TogglSecs = togglSecs
		e.MeetingSecs = mtgSecs
		e.DeepWorkSecs = dwSecs
		e.SourceBreakdown = srcBreakdown

		hours := float64(e.AttributedSecs) / 3600.0
		cost := hours * hourlyCost
		e.EstimatedCostNok = tempoRound2(cost)
		if e.DealAmountNok > 0 {
			if hours > 0 {
				e.EffectiveHourlyRateNok = tempoRound1(e.DealAmountNok / hours)
			}
			e.EstimatedMarginNok = tempoRound2(e.DealAmountNok - cost)
			e.MarginPct = tempoRound1(((e.DealAmountNok - cost) / e.DealAmountNok) * 100.0)
			totalDealValue += e.DealAmountNok
			totalPricedCost += cost
			pricedHours += hours
		}
		e.MarginHealth = tempoMarginHealth(e.DealAmountNok, e.MarginPct)
		outClients = append(outClients, e)
		attributedSecs += e.AttributedSecs
		autoSecs += e.AutoSecs
		manualSecs += e.TogglSecs
	}
	sort.Slice(outClients, func(i, j int) bool {
		if outClients[i].AttributedSecs != outClients[j].AttributedSecs {
			return outClients[i].AttributedSecs > outClients[j].AttributedSecs
		}
		return outClients[i].Company < outClients[j].Company
	})

	outUnattr := make([]AttributionUnattributedBucket, 0, len(unattrMap))
	var unattrSecs int64
	for key, u := range unattrMap {
		secs := apportioned["u:"+key]
		if secs <= 0 {
			continue
		}
		u.bucket.Seconds = secs
		unattrSecs += secs
		outUnattr = append(outUnattr, u.bucket)
	}
	sort.Slice(outUnattr, func(i, j int) bool {
		if outUnattr[i].Seconds != outUnattr[j].Seconds {
			return outUnattr[i].Seconds > outUnattr[j].Seconds
		}
		return outUnattr[i].Label < outUnattr[j].Label
	})

	internalSecs := apportioned["sys:internal"]
	idleSecs := apportioned["sys:idle"]

	sources := make([]string, 0, len(sourceSet))
	for k := range sourceSet {
		sources = append(sources, k)
	}
	sort.Strings(sources)

	rep := AttributionReport{
		Schema:             tempoAttributionSchema,
		GeneratedAt:        now.UTC().Format(time.RFC3339),
		Producer:           "omarchy-tempo",
		Sources:            sources,
		WorkweekRevision:   wwRev,
		WorkweekApproved:   wwApproved,
		WorkweekFeedStatus: feedStatus,
		HourlyCostNok:      hourlyCost,
		TotalSecs:          attributedSecs + unattrSecs + internalSecs,
		AttributedSecs:     attributedSecs,
		AutoAttributedSecs: autoSecs,
		ManualTogglSecs:    manualSecs,
		InternalSecs:       internalSecs,
		IdleSecs:           idleSecs,
		UnattributedSecs:   unattrSecs,
		Clients:            outClients,
		Unattributed:       outUnattr,
	}
	if minStartMs > 0 && maxEndMs > 0 {
		rep.WindowStart = time.UnixMilli(minStartMs).UTC().Format(time.RFC3339)
		rep.WindowEnd = time.UnixMilli(maxEndMs).UTC().Format(time.RFC3339)
	}
	if workSecs := attributedSecs + unattrSecs; workSecs > 0 {
		rep.AttributionCoveragePct = tempoRound1(float64(attributedSecs) / float64(workSecs) * 100.0)
	}
	if attributedSecs > 0 {
		rep.ZeroManualTimerPct = tempoRound1(float64(autoSecs) / float64(attributedSecs) * 100.0)
	}
	if totalDealValue > 0 {
		rep.TotalDealValueNok = tempoRound2(totalDealValue)
		rep.TotalEstimatedCostNok = tempoRound2(totalPricedCost)
		rep.TotalEstimatedMarginNok = tempoRound2(totalDealValue - totalPricedCost)
		rep.BlendedMarginPct = tempoRound1(((totalDealValue - totalPricedCost) / totalDealValue) * 100.0)
		if pricedHours > 0 {
			rep.BlendedEffectiveRateNok = tempoRound1(totalDealValue / pricedHours)
		}
	}
	return rep
}

func demoAttributionReport(now time.Time) AttributionReport {
	base := now.Truncate(time.Hour).Add(-6 * time.Hour)
	ctx := &StartsideContext{
		Schema:        startsideContextSchema,
		GeneratedAt:   now.UTC().Format(time.RFC3339),
		Currency:      "NOK",
		HourlyCostNok: 1450,
		Clients: []StartsideClient{
			{
				ClientKey:     "nordic-logistics-as",
				Company:       "Nordic Logistics AS",
				CompanyDomain: "nordiclogistics.no",
				Domains:       []string{"nordiclogistics.no"},
				DealID:        "demo-1",
				DealName:      "Growth Engine Q1",
				Stage:         "Proposal",
				AmountNok:     240000,
				Keywords:      []string{"nordic logistics", "nordiclogistics"},
			},
			{
				ClientKey:     "fjord-energi-as",
				Company:       "Fjord Energi AS",
				CompanyDomain: "fjordenergi.no",
				Domains:       []string{"fjordenergi.no"},
				DealID:        "demo-2",
				DealName:      "HubSpot & Attribution Pilot",
				Stage:         "Discovery",
				AmountNok:     95000,
				Keywords:      []string{"fjord energi", "fjordenergi"},
			},
		},
		Meetings: []StartsideMeeting{
			{
				ID:              "demo-m1",
				Title:           "Nordic Logistics – Konkretisering",
				Company:         "Nordic Logistics AS",
				ClientKey:       "nordic-logistics-as",
				Start:           base.Format(time.RFC3339),
				End:             base.Add(90 * time.Minute).Format(time.RFC3339),
				AttendeeDomains: []string{"nordiclogistics.no"},
			},
			{
				ID:       "demo-m2",
				Title:    "Intern ukesmøte",
				Start:    base.Add(3 * time.Hour).Format(time.RFC3339),
				End:      base.Add(3*time.Hour + 30*time.Minute).Format(time.RFC3339),
				Internal: true,
			},
		},
	}
	feed := &WorkweekFeed{
		Schema:              workweekFeedSchema,
		Revision:            3,
		TimeZone:            "Europe/Oslo",
		ParticipantApproved: true,
		LocalOnly:           true,
		Intervals: []WorkweekInterval{
			{
				ID: "d1", StartMs: base.UnixMilli(), EndMs: base.Add(90 * time.Minute).UnixMilli(),
				DurationMs: 5400_000, DurationSeconds: 5400, Category: "Meetings", Label: "Zoom call", Source: "observed",
				App: "us.zoom.xos",
			},
			{
				ID: "d2", StartMs: base.Add(90 * time.Minute).UnixMilli(), EndMs: base.Add(3 * time.Hour).UnixMilli(),
				DurationMs: 5400_000, DurationSeconds: 5400, Category: "Preparation", Label: "Nordic Logistics proposal", Source: "observed",
				App: "com.google.Chrome", BrowserHost: "nordiclogistics.no",
			},
			{
				ID: "d3", StartMs: base.Add(3*time.Hour + 30*time.Minute).UnixMilli(), EndMs: base.Add(5 * time.Hour).UnixMilli(),
				DurationMs: 5400_000, DurationSeconds: 5400, Category: "Research", Label: "Fjord Energi audit", Source: "observed",
				App: "com.google.Chrome", BrowserHost: "fjordenergi.no",
			},
		},
	}
	return ComputeAttribution(feed, nil, Snapshot{}, ctx, 0, now)
}

func runAttributionPipeline(
	s Store,
	workweekPath, contextPath, startsideURL string,
	hourlyCost float64,
	push bool,
	allowUnapproved bool,
	demo bool,
	now time.Time,
) (AttributionReport, bool, error) {
	if demo {
		if push {
			return AttributionReport{}, false, errors.New("cannot combine --demo with --push: demo mode never sends data to Startside")
		}
		return demoAttributionReport(now), false, nil
	}
	feed, feedStatus, err := loadWorkweekFeed(workweekPath)
	if err != nil {
		return AttributionReport{}, false, fmt.Errorf("workweek feed: %w", err)
	}
	if push && feed != nil && !feed.ParticipantApproved && !allowUnapproved {
		return AttributionReport{}, false, errors.New("refusing to push unapproved Workweek feed; review in Workweek first or pass --allow-unapproved")
	}
	var ctx *StartsideContext
	if strings.TrimSpace(contextPath) != "" {
		ctx, err = loadStartsideContextFile(contextPath)
		if err != nil {
			return AttributionReport{}, false, fmt.Errorf("startside context file: %w", err)
		}
	} else if strings.TrimSpace(startsideURL) != "" {
		ctx, err = fetchStartsideContext(startsideURL, nil)
		if err != nil {
			return AttributionReport{}, false, fmt.Errorf("startside context: %w", err)
		}
	}
	local := s.readLocalActivities()
	toggl := s.cached()
	rep := ComputeAttribution(feed, local, toggl, ctx, hourlyCost, now)
	rep.WorkweekFeedStatus = feedStatus
	if err := privateJSON(s.attributionCachePath(), rep); err != nil {
		return rep, false, err
	}
	dedup := false
	if push {
		if strings.TrimSpace(startsideURL) == "" {
			return rep, false, errors.New("--startside URL is required for --push")
		}
		dedup, err = pushAttributionReport(startsideURL, rep, nil)
		if err != nil {
			return rep, false, err
		}
	}
	return rep, dedup, nil
}

func formatAttributionTable(rep AttributionReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "AUTO CLIENT & MARGIN ATTRIBUTION (%s)\n", rep.GeneratedAt)
	fmt.Fprintf(&b, "Auto: %.1fh (%.1f%% zero-manual-timer) · Coverage: %.1f%% · Blended rate: %.0f NOK/h · Margin: %.1f%%\n",
		float64(rep.AutoAttributedSecs)/3600.0, rep.ZeroManualTimerPct, rep.AttributionCoveragePct,
		rep.BlendedEffectiveRateNok, rep.BlendedMarginPct)
	if rep.WorkweekFeedStatus == "missing" {
		b.WriteString("Note: Workweek Discovery feed not found locally; using calendar/local/Toggl sources only.\n")
	}
	b.WriteString("\n")
	if len(rep.Clients) == 0 {
		b.WriteString("No attributed client activity yet.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "%-26s %6s %10s %10s %8s %-10s %s\n", "CLIENT", "HOURS", "DEAL NOK", "RATE/H", "MARGIN", "HEALTH", "EVIDENCE")
	for _, c := range rep.Clients {
		ev := strings.Join(c.Reasons, ", ")
		if len(ev) > 36 {
			ev = ev[:35] + "…"
		}
		fmt.Fprintf(&b, "%-26s %5.1fh %10.0f %10.0f %7.1f%% %-10s %s\n",
			fit(c.Company, 26), float64(c.AttributedSecs)/3600.0, c.DealAmountNok,
			c.EffectiveHourlyRateNok, c.MarginPct, c.MarginHealth, ev)
	}
	return b.String()
}

func runAttributeCLI(args []string) error {
	fs := flag.NewFlagSet("attribute", flag.ContinueOnError)
	workweekPath := fs.String("workweek", defaultWorkweekFeedPath(), "Path to workweek-discovery attribution-feed.json")
	contextPath := fs.String("context", "", "Optional local Startside context JSON file (skips HTTP fetch)")
	startsideURL := fs.String("startside", defaultStartsideBaseURL(), "Startside loopback base URL")
	hourlyCost := fs.Float64("hourly-cost", 0, "Override internal hourly cost in NOK")
	push := fs.Bool("push", false, "Push attribution report to local Startside /api/attribution/ingest")
	allowUnapproved := fs.Bool("allow-unapproved", false, "Allow pushing an unapproved local Workweek preview feed")
	asJSON := fs.Bool("json", false, "Output attribution-report/1 JSON")
	demo := fs.Bool("demo", false, "Use fictional demo data")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rep, dedup, err := runAttributionPipeline(
		defaultStore(),
		*workweekPath,
		*contextPath,
		*startsideURL,
		*hourlyCost,
		*push,
		*allowUnapproved,
		*demo,
		time.Now(),
	)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Print(formatAttributionTable(rep))
	if *push {
		if dedup {
			fmt.Println("Pushed to Startside (deduplicated).")
		} else {
			fmt.Println("Pushed to Startside.")
		}
	}
	return nil
}

func runTrackCLI(args []string) error {
	fs := flag.NewFlagSet("track", flag.ContinueOnError)
	app := fs.String("app", "", "Foreground app identifier or name")
	host := fs.String("host", "", "Optional browser host (sensitive hosts are automatically redacted)")
	label := fs.String("label", "", "Activity label")
	category := fs.String("category", "Unclassified", "Activity category")
	duration := fs.Int64("duration", 300, "Duration in seconds")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *duration <= 0 {
		return errors.New("--duration must be positive")
	}
	if strings.TrimSpace(*app) == "" && strings.TrimSpace(*label) == "" {
		return errors.New("provide --app or --label")
	}
	now := time.Now().UTC()
	sample, err := defaultStore().appendLocalActivity(LocalActivitySample{
		Start:       now.Add(-time.Duration(*duration) * time.Second),
		End:         now,
		App:         strings.TrimSpace(*app),
		BrowserHost: strings.TrimSpace(*host),
		Label:       strings.TrimSpace(*label),
		Category:    strings.TrimSpace(*category),
	})
	if err != nil {
		return err
	}
	b, _ := json.Marshal(sample)
	fmt.Println(string(b))
	return nil
}

type attributionMsg struct {
	report AttributionReport
	pushed bool
	dedup  bool
	err    error
}

func (m *model) openAttribution() tea.Cmd {
	m.mode = "attribution"
	m.notice = ""
	m.failed = false
	if m.demo {
		rep := demoAttributionReport(time.Now())
		m.attribution = &rep
		return nil
	}
	if rep, ok := m.store.cachedAttribution(); ok {
		m.attribution = &rep
	}
	return m.refreshAttribution(false)
}

func (m *model) refreshAttribution(push bool) tea.Cmd {
	if m.demo {
		rep := demoAttributionReport(time.Now())
		m.attribution = &rep
		if push {
			m.notice = "DEMO: attribution push preview; Startside unchanged"
		} else {
			m.notice = "DEMO: auto-attribution refreshed"
		}
		m.failed = false
		return nil
	}
	m.busy = true
	store := m.store
	return func() tea.Msg {
		rep, dedup, err := runAttributionPipeline(
			store,
			defaultWorkweekFeedPath(),
			"",
			defaultStartsideBaseURL(),
			0,
			push,
			false,
			false,
			time.Now(),
		)
		return attributionMsg{report: rep, pushed: push, dedup: dedup, err: err}
	}
}

func (m *model) attributionUpdate(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "esc", "m":
		m.mode = ""
	case "r":
		return m.refreshAttribution(false)
	case "p":
		return m.refreshAttribution(true)
	case "q":
		return tea.Quit
	}
	return nil
}

func (m model) attributionView() string {
	w := m.width - 2
	var body strings.Builder
	if m.attribution == nil {
		body.WriteString(color("NO ATTRIBUTION DATA YET", cyan) + "\n\n")
		body.WriteString("Connect Startside & Workweek Discovery, then press R to compute.\n")
	} else {
		rep := *m.attribution
		body.WriteString(color(fmt.Sprintf("ZERO-MANUAL-TIMER: %.1f%%  ·  COVERAGE: %.1f%%  ·  BLENDED RATE: %.0f NOK/h  ·  MARGIN: %.1f%%",
			rep.ZeroManualTimerPct, rep.AttributionCoveragePct, rep.BlendedEffectiveRateNok, rep.BlendedMarginPct), cyan) + "\n\n")
		maxSecs := int64(1)
		for _, c := range rep.Clients {
			maxSecs = max(maxSecs, c.AttributedSecs)
		}
		header := fmt.Sprintf("%-24s %6s  %-14s %9s %7s %-8s", "CLIENT", "HOURS", "SHARE", "RATE/H", "MARGIN", "HEALTH")
		body.WriteString(color(header, muted) + "\n")
		maxRows := max(3, m.height-12)
		for i, c := range rep.Clients {
			if i >= maxRows {
				break
			}
			cHealth := green
			if c.MarginHealth == "watch" {
				cHealth = violet
			} else if c.MarginHealth == "at_risk" {
				cHealth = red
			} else if c.MarginHealth == "unpriced" {
				cHealth = muted
			}
			line := fmt.Sprintf("%-24s %6s  ", fit(c.Company, 24), hour(c.AttributedSecs)) +
				color(fmt.Sprintf("%-14s", bar(c.AttributedSecs, maxSecs, 14)), violet) +
				fmt.Sprintf(" %9.0f %6.1f%% ", c.EffectiveHourlyRateNok, c.MarginPct) +
				color(fmt.Sprintf("%-8s", c.MarginHealth), cHealth)
			body.WriteString(line + "\n")
		}
		if len(rep.Clients) == 0 {
			body.WriteString(color("No matched client intervals yet.", muted) + "\n")
		}
		body.WriteString("\n" + color(fmt.Sprintf("Auto: %s · Manual Toggl: %s · Internal: %s · Unattributed: %s · Idle: %s",
			hour(rep.AutoAttributedSecs), hour(rep.ManualTogglSecs), hour(rep.InternalSecs),
			hour(rep.UnattributedSecs), hour(rep.IdleSecs)), muted) + "\n")
	}
	if m.notice != "" {
		c := green
		if m.failed {
			c = red
		}
		body.WriteString("\n" + color(fit(m.notice, max(20, w-6)), c) + "\n")
	}
	body.WriteString("\n" + keycap("R", "recompute") + "  " + keycap("P", "push to startside") + "  " + keycap("Esc", "back") + "  " + keycap("Q", "quit"))
	panelHeight := max(12, m.height-6)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, panel(icon("◈", "*")+" CLIENT & MARGIN ATTRIBUTION", body.String(), min(w, 108), panelHeight, cyan))
}
