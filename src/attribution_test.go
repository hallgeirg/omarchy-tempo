package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestComputeAttributionZeroManualTimersNoDoubleCountingAndNoFutureWork(t *testing.T) {
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	now := base.Add(4 * time.Hour)
	ctx := &StartsideContext{
		Schema:        startsideContextSchema,
		GeneratedAt:   base.Format(time.RFC3339),
		Currency:      "NOK",
		HourlyCostNok: 1500,
		Clients: []StartsideClient{
			{
				ClientKey:     "acme-as",
				Company:       "Acme AS",
				CompanyDomain: "acme.no",
				Domains:       []string{"acme.no"},
				DealID:        "1001",
				DealName:      "Acme Growth Retainer",
				Stage:         "Proposal",
				AmountNok:     150000,
				Keywords:      []string{"acme", "acme as"},
			},
			{
				ClientKey:     "beta-as",
				Company:       "Beta AS",
				CompanyDomain: "beta.no",
				Domains:       []string{"beta.no"},
				AmountNok:     80000,
				Keywords:      []string{"beta"},
			},
		},
		Meetings: []StartsideMeeting{
			{
				ID:              "m1",
				Title:           "Acme Kickoff",
				Company:         "Acme AS",
				ClientKey:       "acme-as",
				Start:           base.Format(time.RFC3339),
				End:             base.Add(time.Hour).Format(time.RFC3339),
				AttendeeDomains: []string{"acme.no"},
			},
			{
				ID:       "m2",
				Title:    "Intern ukesmøte",
				Start:    base.Add(2 * time.Hour).Format(time.RFC3339),
				End:      base.Add(2*time.Hour + 30*time.Minute).Format(time.RFC3339),
				Internal: true,
			},
			{
				ID:        "m-future",
				Title:     "Acme Future Review",
				Company:   "Acme AS",
				ClientKey: "acme-as",
				Start:     now.Add(2 * time.Hour).Format(time.RFC3339),
				End:       now.Add(3 * time.Hour).Format(time.RFC3339),
			},
		},
	}

	// Overlapping Workweek Zoom observation during the 1h meeting (must NOT double count),
	// followed by 1h browser work on app.acme.no, plus 15m sensitive bank activity (must stay redacted).
	feed := &WorkweekFeed{
		Schema:              workweekFeedSchema,
		Revision:            4,
		TimeZone:            "Europe/Oslo",
		ParticipantApproved: true,
		LocalOnly:           true,
		Intervals: []WorkweekInterval{
			{
				ID: "w1", StartMs: base.UnixMilli(), EndMs: base.Add(time.Hour).UnixMilli(),
				DurationMs: 3600_000, DurationSeconds: 3600, Category: "Meetings", Label: "Zoom", Source: "observed",
				App: "us.zoom.xos",
			},
			{
				ID: "w2", StartMs: base.Add(time.Hour).UnixMilli(), EndMs: base.Add(2 * time.Hour).UnixMilli(),
				DurationMs: 3600_000, DurationSeconds: 3600, Category: "Preparation", Label: "Proposal deck", Source: "observed",
				App: "com.google.Chrome", BrowserHost: "app.acme.no",
			},
			{
				ID: "w3", StartMs: base.Add(3 * time.Hour).UnixMilli(), EndMs: base.Add(3*time.Hour + 15*time.Minute).UnixMilli(),
				DurationMs: 900_000, DurationSeconds: 900, Category: "Administration", Label: "Bank", Source: "observed",
				App: "com.google.Chrome", BrowserHost: "login.dnb.no",
			},
		},
	}

	rep := ComputeAttribution(feed, nil, Snapshot{}, ctx, 0, now)

	if rep.ZeroManualTimerPct != 100.0 {
		t.Fatalf("expected 100%% zero manual timer, got %v", rep.ZeroManualTimerPct)
	}
	if rep.AttributedSecs != 7200 {
		t.Fatalf("expected exactly 7200s (no double counting and no future meeting), got %d", rep.AttributedSecs)
	}
	if rep.InternalSecs != 1800 {
		t.Fatalf("expected 1800s internal, got %d", rep.InternalSecs)
	}
	if rep.UnattributedSecs != 900 {
		t.Fatalf("expected 900s redacted unattributed, got %d", rep.UnattributedSecs)
	}
	if rep.WorkweekRevision != 4 || !rep.WorkweekApproved {
		t.Fatalf("missing Workweek provenance: rev=%d approved=%v", rep.WorkweekRevision, rep.WorkweekApproved)
	}
	c := rep.Clients[0]
	if c.EstimatedCostNok != 3000 || c.MarginPct != 98.0 || c.EffectiveHourlyRateNok != 75000 || c.MarginHealth != "healthy" {
		t.Fatalf("unexpected margin metrics: %+v", c)
	}
	if len(rep.Unattributed) != 1 || rep.Unattributed[0].Reason != "redacted_private_context" || rep.Unattributed[0].Host != "" {
		t.Fatalf("sensitive host was not cleanly redacted: %+v", rep.Unattributed)
	}
}

func TestAdjacentProximityIsBoundedAndPrivateActivityNeverOverrides(t *testing.T) {
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	ctx := &StartsideContext{
		Schema:      startsideContextSchema,
		GeneratedAt: base.Format(time.RFC3339),
		Clients: []StartsideClient{
			{ClientKey: "acme-as", Company: "Acme AS", CompanyDomain: "acme.no", Domains: []string{"acme.no"}, AmountNok: 100000, Keywords: []string{"acme"}},
			{ClientKey: "beta-as", Company: "Beta AS", CompanyDomain: "beta.no", Domains: []string{"beta.no"}, AmountNok: 100000, Keywords: []string{"beta"}},
		},
		Meetings: []StartsideMeeting{
			{
				ID: "m1", Title: "Acme Review", Company: "Acme AS", ClientKey: "acme-as",
				Start: base.Format(time.RFC3339), End: base.Add(time.Hour).Format(time.RFC3339),
			},
		},
	}

	// 1) A 3-hour generic Preparation interval ending at meeting start: ONLY the final 15 minutes
	//    should receive low-confidence calendar_adjacent attribution, NOT all 3 hours!
	// 2) 10 minutes of 1Password during the customer meeting must remain redacted & unattributed!
	// 3) 20 minutes browsing beta.no during Acme's meeting must attribute to Beta AS as DeepWork (low confidence, conflict noted).
	feed := &WorkweekFeed{
		Schema: workweekFeedSchema, ParticipantApproved: true,
		Intervals: []WorkweekInterval{
			{
				ID: "prep", StartMs: base.Add(-3 * time.Hour).UnixMilli(), EndMs: base.UnixMilli(),
				Category: "Preparation", Label: "Slides", Source: "observed", App: "com.apple.iWork.Keynote",
			},
			{
				ID: "pw", StartMs: base.UnixMilli(), EndMs: base.Add(10 * time.Minute).UnixMilli(),
				Category: "Administration", Label: "Private app", Source: "observed", HostRedacted: true,
			},
			{
				ID: "conflict", StartMs: base.Add(10 * time.Minute).UnixMilli(), EndMs: base.Add(30 * time.Minute).UnixMilli(),
				Category: "Research", Label: "Beta docs", Source: "observed", App: "com.google.Chrome", BrowserHost: "beta.no",
			},
		},
	}

	rep := ComputeAttribution(feed, nil, Snapshot{}, ctx, 0, base.Add(2*time.Hour))

	byKey := map[string]AttributionClientEntry{}
	for _, c := range rep.Clients {
		byKey[c.ClientKey] = c
	}
	// Acme gets: 15m (900s) bounded adjacent prep + 30m (1800s) remaining calendar meeting = 2700s.
	if byKey["acme-as"].AttributedSecs != 2700 {
		t.Fatalf("acme attributedSeconds = %d, want 2700 (900s bounded prep + 1800s remaining meeting)", byKey["acme-as"].AttributedSecs)
	}
	// Beta gets: 20m (1200s) as DeepWork (NOT meeting) with low confidence & conflict reason.
	beta := byKey["beta-as"]
	if beta.AttributedSecs != 1200 || beta.MeetingSecs != 0 || beta.DeepWorkSecs != 1200 || beta.Confidence != "low" {
		t.Fatalf("unexpected conflicting-domain attribution for Beta: %+v", beta)
	}
	// Redacted 10m (600s) + earlier 2h45m (9900s) prep must be unattributed = 10500s.
	if rep.UnattributedSecs != 10500 {
		t.Fatalf("unattributedSeconds = %d, want 10500 (9900s out-of-window prep + 600s redacted)", rep.UnattributedSecs)
	}
}

func TestLoopbackEnforcementConsentGateAndDemoPushRejection(t *testing.T) {
	s := testStore(t)
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// Remote Startside URL must be rejected.
	if _, err := validateLoopbackURL("https://evil.example.com"); err == nil {
		t.Fatal("expected remote URL to be rejected")
	}
	if _, err := validateLoopbackURL("http://127.0.0.1:7979"); err != nil {
		t.Fatalf("expected loopback URL to be accepted, got %v", err)
	}

	// --demo + --push must be rejected.
	if _, _, err := runAttributionPipeline(s, "", "", defaultStartsideURL, 0, true, false, true, base); err == nil {
		t.Fatal("expected --demo --push to be rejected")
	}

	// Unapproved Workweek feed must be refused when pushing unless explicitly allowed.
	feedPath := filepath.Join(t.TempDir(), "feed.json")
	_ = privateJSON(feedPath, WorkweekFeed{
		Schema: workweekFeedSchema, Revision: 2, ParticipantApproved: false, LocalOnly: true,
	})
	if _, _, err := runAttributionPipeline(s, feedPath, "", defaultStartsideURL, 0, true, false, false, base); err == nil {
		t.Fatal("expected unapproved Workweek feed push to be refused")
	}
}

func TestLocalTrackPrivacyRedactionAndPipelinePush(t *testing.T) {
	s := testStore(t)
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	safe, err := s.appendLocalActivity(LocalActivitySample{
		Start: base, End: base.Add(30 * time.Minute),
		App: "com.google.Chrome", BrowserHost: "https://docs.acme.no/spec", Label: "Acme spec", Category: "Preparation",
	})
	if err != nil || safe.BrowserHost != "docs.acme.no" || safe.HostRedacted {
		t.Fatalf("unexpected safe sample: %+v, err=%v", safe, err)
	}
	priv, err := s.appendLocalActivity(LocalActivitySample{
		Start: base.Add(30 * time.Minute), End: base.Add(40 * time.Minute),
		App: "com.1password.1password", Label: "Secret Vault", Category: "Administration",
	})
	if err != nil || !priv.HostRedacted || priv.App != "" || priv.Label != "Private app" {
		t.Fatalf("denied app was not redacted: %+v, err=%v", priv, err)
	}

	st, err := os.Stat(s.activityLogPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on activity log, got %v err=%v", st, err)
	}

	var receivedKey string
	var receivedReport AttributionReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/attribution/context":
			json.NewEncoder(w).Encode(StartsideContext{
				Schema:        startsideContextSchema,
				GeneratedAt:   base.Format(time.RFC3339),
				Currency:      "NOK",
				HourlyCostNok: 1450,
				Clients: []StartsideClient{
					{ClientKey: "acme-as", Company: "Acme AS", CompanyDomain: "acme.no", Domains: []string{"acme.no"}, AmountNok: 100000},
				},
			})
		case "/api/attribution/ingest":
			receivedKey = r.Header.Get("Idempotency-Key")
			if err := json.NewDecoder(r.Body).Decode(&receivedReport); err != nil {
				t.Errorf("decode pushed report: %v", err)
			}
			json.NewEncoder(w).Encode(map[string]any{"ingested": true, "deduplicated": false})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rep, dedup, err := runAttributionPipeline(s, filepath.Join(t.TempDir(), "missing.json"), "", srv.URL, 0, true, false, false, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("pipeline failed: %v", err)
	}
	if dedup {
		t.Fatal("expected deduplicated=false")
	}
	if receivedKey == "" || !strings.HasPrefix(receivedKey, "tempo-") {
		t.Fatalf("missing Idempotency-Key: %q", receivedKey)
	}
	if rep.WorkweekFeedStatus != "missing" {
		t.Fatalf("expected workweekFeedStatus=missing, got %q", rep.WorkweekFeedStatus)
	}
	if rep.AttributedSecs != 1800 || len(receivedReport.Clients) != 1 || receivedReport.Clients[0].ClientKey != "acme-as" {
		t.Fatalf("unexpected pushed report: %+v", receivedReport)
	}

	// Verify status() preserves Toggl connection error while surfacing auto-attribution!
	stMap := status(s)
	if stMap["auto_attributed"] != true || stMap["auto_top_client"] != "Acme AS" {
		t.Fatalf("expected status() to surface cached auto-attribution: %+v", stMap)
	}
	if stMap["error"] != "Click to connect Toggl" {
		t.Fatalf("expected status() to preserve Toggl connection state: %+v", stMap)
	}
}

func TestAttributionTUIViewFitsTerminalAndHandlesKeys(t *testing.T) {
	for _, size := range [][2]int{{120, 42}, {90, 32}, {160, 52}} {
		m := initial(true)
		m.width = size[0]
		m.height = size[1]
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("m")})
		got := next.(model)
		if got.mode != "attribution" || got.attribution == nil {
			t.Fatalf("expected attribution mode with demo report, got mode=%q", got.mode)
		}
		view := got.View()
		lines := strings.Split(view, "\n")
		if len(lines) > got.height {
			t.Errorf("size %v: height %d > %d", size, len(lines), got.height)
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > got.width {
				t.Errorf("size %v: width %d > %d", size, ansi.StringWidth(line), got.width)
			}
		}
		plain := ansi.Strip(view)
		if !strings.Contains(plain, "CLIENT & MARGIN ATTRIBUTION") || !strings.Contains(plain, "Nordic Logistics") {
			t.Fatalf("missing attribution content in TUI view:\n%s", plain)
		}
		back, _ := got.Update(tea.KeyMsg{Type: tea.KeyEsc})
		if back.(model).mode != "" {
			t.Fatalf("expected Esc to exit attribution mode, got %q", back.(model).mode)
		}
	}
}

func TestOverlapPriorityMatchesStartsideAndHamiltonRoundingPreventsInflation(t *testing.T) {
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	ctx := &StartsideContext{
		Schema:      startsideContextSchema,
		GeneratedAt: base.Format(time.RFC3339),
		Clients: []StartsideClient{
			{ClientKey: "acme-as", Company: "Acme AS", CompanyDomain: "acme.no", Domains: []string{"acme.no"}, AmountNok: 100000, Keywords: []string{"acme"}},
			{ClientKey: "beta-as", Company: "Beta AS", CompanyDomain: "beta.no", Domains: []string{"beta.no"}, AmountNok: 100000, Keywords: []string{"beta"}},
		},
		// Earlier internal meeting overlaps customer meeting: customer meeting must win (matching Startside).
		Meetings: []StartsideMeeting{
			{ID: "m-int", Title: "Intern blokk", Start: base.Format(time.RFC3339), End: base.Add(time.Hour).Format(time.RFC3339), Internal: true},
			{ID: "m-cust", Title: "Acme Sync", Company: "Acme AS", ClientKey: "acme-as", Start: base.Format(time.RFC3339), End: base.Add(time.Hour).Format(time.RFC3339)},
		},
	}
	rep := ComputeAttribution(nil, nil, Snapshot{}, ctx, 0, base.Add(2*time.Hour))
	if rep.AttributedSecs != 3600 || rep.InternalSecs != 0 {
		t.Fatalf("customer meeting should outrank overlapping internal meeting: attributed=%d internal=%d", rep.AttributedSecs, rep.InternalSecs)
	}

	// Two consecutive 500ms intervals across two clients must total 1s (not 2s!).
	feed := &WorkweekFeed{
		Schema: workweekFeedSchema, ParticipantApproved: true,
		Intervals: []WorkweekInterval{
			{ID: "f1", StartMs: base.UnixMilli(), EndMs: base.UnixMilli() + 500, Category: "Research", Label: "A", Source: "observed", BrowserHost: "acme.no"},
			{ID: "f2", StartMs: base.UnixMilli() + 500, EndMs: base.UnixMilli() + 1000, Category: "Research", Label: "B", Source: "observed", BrowserHost: "beta.no"},
		},
	}
	rep2 := ComputeAttribution(feed, nil, Snapshot{}, &StartsideContext{Schema: startsideContextSchema, Clients: ctx.Clients}, 0, base.Add(time.Minute))
	if rep2.AttributedSecs != 1 {
		t.Fatalf("expected 500ms + 500ms across two clients to sum to 1s total, got %d", rep2.AttributedSecs)
	}

	// Overlapping redacted local sample during a reported Workweek interval must stay unattributed,
	// and observed Idle during a scheduled customer meeting must remain Idle (not billed to client).
	feed3 := &WorkweekFeed{
		Schema: workweekFeedSchema, ParticipantApproved: true,
		Intervals: []WorkweekInterval{
			{ID: "rep1", StartMs: base.UnixMilli(), EndMs: base.Add(20 * time.Minute).UnixMilli(), Category: "Preparation", Label: "Acme prep", Source: "reported"},
			{ID: "idle1", StartMs: base.Add(20 * time.Minute).UnixMilli(), EndMs: base.Add(50 * time.Minute).UnixMilli(), Category: "Idle", Label: "Away", Source: "observed"},
		},
	}
	local3 := []LocalActivitySample{
		{Start: base.Add(5 * time.Minute), End: base.Add(15 * time.Minute), App: "com.1password.1password", Label: "Vault", Category: "Administration"},
	}
	ctx3 := &StartsideContext{
		Schema:  startsideContextSchema,
		Clients: ctx.Clients,
		Meetings: []StartsideMeeting{
			{ID: "m-cal", Title: "Acme Sync", Company: "Acme AS", ClientKey: "acme-as", Start: base.Add(20 * time.Minute).Format(time.RFC3339), End: base.Add(50 * time.Minute).Format(time.RFC3339)},
		},
	}
	rep3 := ComputeAttribution(feed3, local3, Snapshot{}, ctx3, 0, base.Add(2*time.Hour))
	// 10m non-redacted reported prep (600s) attributed; 10m redacted overlap (600s) unattributed; 30m observed idle (1800s) stays Idle!
	if rep3.AttributedSecs != 600 || rep3.UnattributedSecs != 600 || rep3.IdleSecs != 1800 {
		t.Fatalf("expected attributed=600 unattr=600 idle=1800, got attributed=%d unattr=%d idle=%d",
			rep3.AttributedSecs, rep3.UnattributedSecs, rep3.IdleSecs)
	}
}
