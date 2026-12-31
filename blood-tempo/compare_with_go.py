#!/usr/bin/env python3
"""Compare tempo-blood with the Go code it was ported from.

Copies the Go sources in ../src to a disposable directory under TMPDIR, adds a small harness
there, and runs both programs on the same input: the cases in the Go tests, then seeded random
ones. Nothing in ../src changes. Python 3.9+, standard library only.
"""

import argparse
import copy
import datetime
import ipaddress
import json
import os
import random
import re
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
import unicodedata
import urllib.parse
from pathlib import Path

GO_VERSION = "1.26.10"
MINUTE_MS = 60_000
HOUR = 3600
UTC = datetime.timezone(datetime.timedelta(0))
FEED_SCHEMA = "workweek-attribution-feed/1"
CONTEXT_SCHEMA = "startside-attribution-context/1"
PRIVATE_APP = "Private app"
REDACTED_BROWSER = "Redacted browser activity"

# Zones whose clocks never change at midnight. Go handles all of these correctly.
ZONES = (
    "UTC",
    "Europe/Oslo",
    "America/New_York",
    "Australia/Lord_Howe",
    "Asia/Kathmandu",
    "Pacific/Auckland",
)

HARNESS = r"""package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type parityCase struct {
	Kind  string          `json:"kind"`
	Input json.RawMessage `json:"input"`
}

type parityActivity = LocalActivitySample

func parityMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Go sums and sorts over maps, so ties can come out in several ways. Collect them all.
func parityVariants(t *testing.T, runs int, compute func() any) []json.RawMessage {
	seen := map[string]bool{}
	var out []json.RawMessage
	for i := 0; i < runs; i++ {
		b, err := json.Marshal(compute())
		parityMust(t, err)
		if !seen[string(b)] {
			seen[string(b)] = true
			out = append(out, b)
		}
	}
	return out
}

func paritySplit(t *testing.T, raw []byte) any {
	var in struct {
		Timezone string    `json:"timezone"`
		Now      time.Time `json:"now"`
		Raw      bool      `json:"raw"`
		Entries  []Entry   `json:"entries"`
	}
	parityMust(t, json.Unmarshal(raw, &in))
	loc, err := time.LoadLocation(in.Timezone)
	parityMust(t, err)
	now := in.Now.In(loc)
	out := map[string]any{"timezone": in.Timezone, "now": now.UTC().Format(time.RFC3339Nano)}
	data := Snapshot{Entries: in.Entries}
	if in.Raw {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/me" {
				_, _ = w.Write([]byte("{}"))
				return
			}
			_ = json.NewEncoder(w).Encode(in.Entries)
		}))
		defer server.Close()
		dir := t.TempDir()
		c := newClient(Store{filepath.Join(dir, "config"), filepath.Join(dir, "cache")})
		c.Base, c.Token = server.URL, "parity"
		data, err = c.snapshot(true)
		parityMust(t, err)
		if data.Current != nil {
			out["currentId"] = data.Current.ID
		}
	}
	days, week := daily(data, now)
	y, m, d := now.Date()
	mid := time.Date(y, m, d, 0, 0, 0, 0, loc)
	rows := []any{}
	for i, secs := range days {
		rows = append(rows, map[string]any{"day": mid.AddDate(0, 0, i-6).Format("2006-01-02"), "seconds": secs})
	}
	out["days"], out["weekSeconds"] = rows, week
	entries := []any{}
	for _, e := range data.Entries {
		secs := elapsed(e, now)
		stop := e.Start.Add(time.Duration(secs) * time.Second)
		segments := []any{}
		y, m, d := e.Start.In(loc).Date()
		for b := time.Date(y, m, d, 0, 0, 0, 0, loc); b.Before(stop); b = b.AddDate(0, 0, 1) {
			from, to := b, b.AddDate(0, 0, 1)
			counted := to
			if counted.After(now) {
				counted = now
			}
			if from.Before(e.Start) {
				from = e.Start
			}
			if to.After(stop) {
				to = stop
			}
			if !to.After(from) {
				continue // An entry of zero seconds has no segments.
			}
			segments = append(segments, map[string]any{
				"day": b.Format("2006-01-02"), "start": from.UTC().Format(time.RFC3339Nano),
				"end": to.UTC().Format(time.RFC3339Nano), "durationNs": to.Sub(from).Nanoseconds(),
				"countedSeconds": overlap(e, b, counted, now),
			})
		}
		entries = append(entries, map[string]any{
			"id": e.ID, "elapsedSeconds": secs, "durationNs": stop.Sub(e.Start).Nanoseconds(), "segments": segments,
		})
	}
	out["entries"] = entries
	return out
}

func parityRedact(t *testing.T, raw []byte) any {
	var in []parityActivity
	parityMust(t, json.Unmarshal(raw, &in))
	s := Store{t.TempDir(), t.TempDir()}
	out := []LocalActivitySample{}
	for _, sample := range in {
		safe, err := s.appendLocalActivity(sample)
		parityMust(t, err)
		out = append(out, safe)
	}
	return out
}

func parityAttribute(t *testing.T, raw []byte, runs int) []json.RawMessage {
	var in struct {
		Now        time.Time         `json:"now"`
		Feed       *WorkweekFeed     `json:"feed"`
		Activities []parityActivity  `json:"activities"`
		Toggl      Snapshot          `json:"toggl"`
		Context    *StartsideContext `json:"context"`
		HourlyCost float64           `json:"hourlyCostNok"`
	}
	parityMust(t, json.Unmarshal(raw, &in))
	return parityVariants(t, runs, func() any {
		return ComputeAttribution(in.Feed, in.Activities, in.Toggl, in.Context, in.HourlyCost, in.Now)
	})
}

func TestParity(t *testing.T) {
	b, err := os.ReadFile(os.Getenv("PARITY_IN"))
	parityMust(t, err)
	var cases []parityCase
	parityMust(t, json.Unmarshal(b, &cases))
	runs := 40
	if os.Getenv("PARITY_ONCE") != "" {
		runs = 1
	}
	out := [][]json.RawMessage{}
	for _, c := range cases {
		switch c.Kind {
		case "attribute":
			out = append(out, parityAttribute(t, c.Input, runs))
		case "demo":
			var in struct {
				Now time.Time `json:"now"`
			}
			parityMust(t, json.Unmarshal(c.Input, &in))
			out = append(out, parityVariants(t, runs, func() any { return demoAttributionReport(in.Now) }))
		case "redact":
			out = append(out, parityVariants(t, 1, func() any { return parityRedact(t, c.Input) }))
		case "split-day":
			out = append(out, parityVariants(t, 1, func() any { return paritySplit(t, c.Input) }))
		default:
			t.Fatalf("unknown kind %q", c.Kind)
		}
	}
	b, err = json.Marshal(out)
	parityMust(t, err)
	parityMust(t, os.WriteFile(os.Getenv("PARITY_OUT"), b, 0o600))
}
"""


class Case:
    """One input for both programs. `kind` is the tempo-blood command."""

    def __init__(self, name, kind, data, go_kind=None):
        self.name = name
        self.kind = kind
        self.data = data
        self.go_kind = go_kind or kind


def utc(text):
    return datetime.datetime.fromisoformat(text).replace(tzinfo=UTC)


def rfc3339(moment, extra_ms=0):
    moment = moment + datetime.timedelta(milliseconds=extra_ms)
    text = moment.strftime("%Y-%m-%dT%H:%M:%S")
    millis = moment.microsecond // 1000
    if millis:
        text += f".{millis:03d}".rstrip("0")
    return text + "Z"


def epoch_ms(moment):
    return int(moment.timestamp()) * 1000 + moment.microsecond // 1000


# ---------------------------------------------------------------------------
# Cases from the Go tests


def split_fixtures():
    now = utc("2026-10-19T10:00:00")
    hour = HOUR * 1000
    yield Case(
        "daily_boundary_test: future part of cached entries",
        "split-day",
        {
            "timezone": "UTC",
            "now": rfc3339(now),
            "entries": [
                {"id": 1, "start": rfc3339(now, -hour), "duration": 7200},
                {"id": 2, "start": rfc3339(now, hour), "duration": 3600},
                {"id": 3, "start": rfc3339(now, -2 * hour), "duration": 3600},
                {"id": 4, "start": rfc3339(now, -hour), "duration": -1},
                {"id": 5, "start": rfc3339(now, -12 * hour), "duration": 24 * HOUR},
            ],
        },
    )
    for label, start, end, hours in (
        ("23 hour day", "2026-03-28T23:00:00Z", "2026-03-30T08:00:00Z", 23),
        ("25 hour day", "2026-10-24T22:00:00Z", "2026-10-26T09:00:00Z", 25),
    ):
        yield Case(
            "daily_boundary_test: " + label,
            "split-day",
            {
                "timezone": "Europe/Oslo",
                "now": end,
                "entries": [
                    {"id": 1, "start": start, "duration": hours * HOUR},
                    {"id": 2, "start": start, "duration": (hours + 1) * HOUR},
                ],
            },
        )
    yield Case(
        "core_test: midnight and Monday",
        "split-day",
        {
            "timezone": "UTC",
            "now": "2026-10-04T12:00:00Z",
            "entries": [
                {"id": 1, "start": "2026-10-01T23:00:00Z", "duration": 7200},
                {"id": 2, "start": "2026-09-27T10:00:00Z", "duration": 3600},
                {"id": 3, "start": "2026-09-28T10:00:00Z", "duration": 7200},
            ],
        },
    )
    yield Case(
        "Client.snapshot: merged through a local test server",
        "split-day",
        {
            "timezone": "Europe/Oslo",
            "now": "2026-10-04T12:00:00Z",
            "raw": True,
            "entries": [
                {"id": 1, "wid": 7, "pid": 9, "start": "2026-10-01T21:00:00Z", "duration": 7200},
                {"id": 2, "workspace_id": 5, "start": "2026-10-04T10:00:00Z", "duration": -1},
                {
                    "id": 3,
                    "start": "2026-10-02T10:00:00Z",
                    "duration": 60,
                    "server_deleted_at": "2026-10-03T10:00:00Z",
                },
                {"id": 1, "start": "2026-10-03T10:00:00Z", "duration": 60},
                {"id": 4, "start": "2026-10-03T10:00:00+02:00", "duration": 90, "tags": None},
            ],
        },
    )


def client(key, domain, amount, keywords, **extra):
    row = {
        "clientKey": key,
        "company": key.replace("-", " ").title(),
        "companyDomain": domain,
        "domains": [domain],
        "amountNok": amount,
        "keywords": keywords,
    }
    row.update(extra)
    return row


def interval(base, start_min, end_min, category, label, source="observed", **extra):
    base_ms = epoch_ms(base)
    row = {
        "id": "w",
        "startMs": base_ms + int(start_min * MINUTE_MS),
        "endMs": base_ms + int(end_min * MINUTE_MS),
        "category": category,
        "label": label,
        "source": source,
    }
    row.update(extra)
    return row


def meeting(base, start_min, end_min, meeting_id, title, **extra):
    row = {
        "id": meeting_id,
        "title": title,
        "start": rfc3339(base, start_min * MINUTE_MS),
        "end": rfc3339(base, end_min * MINUTE_MS),
        "internal": False,
        "cancelled": False,
    }
    row.update(extra)
    return row


def feed(intervals, **extra):
    row = {"schema": FEED_SCHEMA, "participantApproved": True, "intervals": intervals}
    row.update(extra)
    return row


def context(clients, meetings=(), **extra):
    row = {"schema": CONTEXT_SCHEMA, "clients": clients, "meetings": list(meetings)}
    row.update(extra)
    return row


def attribution_fixtures():
    base = utc("2026-12-12T09:00:00")
    deal = {"dealId": "1001", "dealName": "Acme Growth Retainer", "stage": "Proposal", "dealCount": 2}
    clients = [
        client("acme-as", "acme.no", 150000, ["acme", "acme as"], **deal),
        client("beta-as", "beta.no", 80000, ["beta"]),
    ]
    yield Case(
        "attribution_test: no double counting, no future work",
        "attribute",
        {
            "now": rfc3339(base, 240 * MINUTE_MS),
            "feed": feed(
                [
                    interval(base, 0, 60, "Meetings", "Zoom", app="us.zoom.xos"),
                    interval(base, 60, 120, "Preparation", "Proposal deck", browserHost="app.acme.no"),
                    interval(base, 180, 195, "Administration", "Bank", browserHost="login.dnb.no"),
                ],
                revision=4,
            ),
            "context": context(
                clients,
                [
                    meeting(base, 0, 60, "m1", "Acme Kickoff", clientKey="acme-as"),
                    meeting(base, 120, 150, "m2", "Intern ukesmøte", internal=True),
                    meeting(base, 360, 420, "m-future", "Acme Future Review", clientKey="acme-as"),
                ],
                hourlyCostNok=1500,
            ),
        },
    )
    yield Case(
        "attribution_test: bounded proximity and private activity",
        "attribute",
        {
            "now": rfc3339(base, 120 * MINUTE_MS),
            "feed": feed(
                [
                    interval(base, -180, 0, "Preparation", "Slides", app="com.apple.iWork.Keynote"),
                    interval(base, 0, 10, "Administration", "Private app", hostRedacted=True),
                    interval(base, 10, 30, "Research", "Beta docs", browserHost="beta.no"),
                ]
            ),
            "context": context(clients, [meeting(base, 0, 60, "m1", "Acme Review", clientKey="acme-as")]),
        },
    )
    overlap = [
        meeting(base, 0, 60, "m-int", "Intern blokk", internal=True),
        meeting(base, 0, 60, "m-cust", "Acme Sync", clientKey="acme-as"),
    ]
    yield Case(
        "attribution_test: client meeting outranks internal",
        "attribute",
        {"now": rfc3339(base, 120 * MINUTE_MS), "context": context(clients, overlap)},
    )
    half = MINUTE_MS / 500
    yield Case(
        "attribution_test: two half seconds",
        "attribute",
        {
            "now": rfc3339(base, MINUTE_MS),
            "feed": feed(
                [
                    interval(base, 0, 1 / half, "Research", "A", browserHost="acme.no"),
                    interval(base, 1 / half, 2 / half, "Research", "B", browserHost="beta.no"),
                ]
            ),
            "context": context(clients),
        },
    )
    yield Case(
        "attribution_test: redacted overlap and idle",
        "attribute",
        {
            "now": rfc3339(base, 120 * MINUTE_MS),
            "feed": feed(
                [
                    interval(base, 0, 20, "Preparation", "Acme prep", source="reported"),
                    interval(base, 20, 50, "Idle", "Away"),
                ]
            ),
            "activities": [
                activity(base, 5, 15, "com.1password.1password", "", "Vault", "Administration"),
            ],
            "context": context(clients, [meeting(base, 20, 50, "m-cal", "Acme Sync", clientKey="acme-as")]),
        },
    )
    yield Case("empty input", "attribute", {"now": rfc3339(base)})
    yield demo_case()


def demo_case():
    """The inputs of Go's demoAttributionReport, whose report the harness asks for directly."""
    now = utc("2026-12-12T15:20:00")
    base = utc("2026-12-12T09:00:00")
    chrome = {"app": "com.google.Chrome"}
    nordic = client("nordic-logistics-as", "nordiclogistics.no", 240000, ["nordic logistics", "nordiclogistics"])
    nordic.update(company="Nordic Logistics AS", dealId="demo-1", dealName="Growth Engine Q1", stage="Proposal")
    fjord = client("fjord-energi-as", "fjordenergi.no", 95000, ["fjord energi", "fjordenergi"])
    fjord.update(company="Fjord Energi AS", dealId="demo-2", dealName="HubSpot & Attribution Pilot", stage="Discovery")
    data = {
        "now": rfc3339(now),
        "feed": feed(
            [
                interval(base, 0, 90, "Meetings", "Zoom call", app="us.zoom.xos"),
                interval(
                    base,
                    90,
                    180,
                    "Preparation",
                    "Nordic Logistics proposal",
                    browserHost="nordiclogistics.no",
                    **chrome,
                ),
                interval(base, 210, 300, "Research", "Fjord Energi audit", browserHost="fjordenergi.no", **chrome),
            ],
            revision=3,
        ),
        "context": context(
            [nordic, fjord],
            [
                meeting(
                    base, 0, 90, "demo-m1", "Nordic Logistics \u2013 Konkretisering", clientKey="nordic-logistics-as"
                ),
                meeting(base, 180, 210, "demo-m2", "Intern ukesmøte", internal=True),
            ],
            hourlyCostNok=1450,
        ),
    }
    return Case("demoAttributionReport", "attribute", data, go_kind="demo")


def activity(base, start_min, end_min, app, host, label, category, **extra):
    row = {
        "start": rfc3339(base, int(start_min * MINUTE_MS)),
        "end": rfc3339(base, int(end_min * MINUTE_MS)),
        "app": app,
        "browserHost": host,
        "label": label,
        "category": category,
    }
    row.update(extra)
    return row


def redact_fixtures():
    base = utc("2026-12-12T10:00:00")
    hosts = [
        "https://docs.acme.no/spec",
        "gmail.com",
        "MAIL.Google.com",
        "x.slack.com:443",
        "slack.com.acme.no",
        "notslack.com",
        "login.dnb.no",
        "min-nettbank.no",
        "http://www.acme.no/?q=1",
        "www.www.acme.no",
        "localhost",
        "acme.no.",
        ".acme.no",
        "a b.no",
        "\u00a0acme.no\u2003",
        "",
        "https://",
        "http://https://acme.no",
        "acme.no#x@y.no",
        "slac\u212a.com",
        "[::1]:80",
        "ftp://mail.google.com",
        "https://%6dail.google.com/path",
        "https://mail.google.com\\path",
        "https://acme.no\\path",
        "https://%61cme.no/x",
        "https:\\\\mail.google.com",
        "https:/mail.google.com",
        "https:mail.google.com",
        "//mail.google.com",
        "view-source:https://mail.google.com",
        "https://acme%2",
        "https://acme%zz.no",
        "https://%ff.no",
        "https://%256dail.google.com",
        "https://acme.no%2Fpath",
        "https://ac%0Ame.no",
        "ac\u0001me.no",
        "\uff4dail.google.com",
        "mail\u3002google\u3002com",
        "acme.no:",
        "acme.no:port",
        "https://me:token@acme.no:8443/x",
        "[::1",
        "[2001:db8::1]:443",
        "https://example.com:65535",
        "https://example.com:65536",
        "https://example.com:000443/",
        "https://example.com:999999999999999999999",
        "https://[2001:db8::1]:8443/",
        "https://[2001:db8::1]:65536/",
        "https://[::ffff:192.0.2.1]/",
        "https://[::ffff:999.0.0.1]/",
        "https://[1:2:3:4:5:6:7::]/",
        "https://[1:2:3:4:5:6:7:8:9]/",
        "https://[1:2:3:4::5:6:7:8]/",
        "https://[face]/",
        "https://[]/",
        "https://[:::]/",
        "https://[::1::2]/",
        "https://[gggg::1]/",
        "https://[::1%25eth0]/",
        "https://[::1]x/",
        "https://192.0.2.1/x",
        "https://192.0.2.1./x",
        "https://256.0.0.1/",
        "https://1.2.3.4.5/",
        "https://01.2.3.4/",
        "https://0x7f.0.0.1/",
        "https://acme.123/",
        "https://acme.0x/",
        "https://acme.0xg/",
        "file://acme.no/x",
        "file://acme.no:80/x",
        "file://me@acme.no/x",
        "https://acme|x.no",
        "https://xn--blbr-roah.no/",
        "https://xn--a.no/",
        "https://xn--gmail-.com/",
        "https://\u0301acme.no/",
        "https://\u05d01a.no/",
        "https://\u65e5\u672c.jp/",
    ]
    apps = [
        "com.google.Chrome",
        "com.1password.1password",
        " Signal ",
        "WhatsApp",
        "my signal",
        "",
        "Workweek Discovery",
    ]
    rows = [activity(base, 0, 30, "com.google.Chrome", h, "Title", "Research") for h in hosts]
    rows += [activity(base, 0, 30, a, "docs.acme.no", "Title", " ") for a in apps]
    for host in ("", "acme.no", "mail.google.com"):
        for label in ("Private title", "", PRIVATE_APP, REDACTED_BROWSER, PRIVATE_APP + " "):
            rows.append(activity(base, 0, 30, "Chrome", host, label, "", hostRedacted=True))
    yield Case("privacy rules: hosts and apps", "redact", rows)
    letters = (
        list(range(0xA1, 0x180))
        + list(range(0x386, 0x3CF))
        + list(range(0x400, 0x4C0))
        + list(range(0x4D0, 0x530))
        + list(range(0x1E00, 0x1F00))
        + [0x212A, 0x212B]
    )
    # The others are read as something else by a browser, and Blood hides those hosts.
    letters = [c for c in letters if c in (0x212A, 0x212B) or is_host_letter(chr(c))]
    host = "x" + "".join(chr(c) for c in letters) + ".no"
    yield Case(
        f"lower case: {len(letters)} Latin, Greek and Cyrillic letters",
        "redact",
        [activity(base, 0, 1, "", host, "", "")],
    )


# ---------------------------------------------------------------------------
# Random cases


def random_split(rng, number):
    zone = rng.choice(ZONES)
    now = utc("2015-01-01T00:00:00") + datetime.timedelta(milliseconds=rng.randrange(20 * 365 * 86_400_000))
    entries = []
    for i in range(rng.randrange(1, 9)):
        start_ms = -rng.randrange(9 * 86_400_000) + rng.choice((0, 3_600_000))
        if rng.random() < 0.7:
            start_ms -= (now.microsecond // 1000 + start_ms) % 1000
        duration = -1 if rng.random() < 0.15 else rng.randrange(3 * 86_400)
        entries.append({"id": i + 1, "start": rfc3339(now, start_ms), "duration": duration})
    data = {"timezone": zone, "now": rfc3339(now), "entries": entries}
    return Case(f"random split {number} ({zone})", "split-day", data)


HOSTS = ("", "", "acme.no", "app.beta.no", "example.com", "mail.google.com", "https://www.gamma.no/x", "sso.acme.no")
LABELS = ("", "Acme notes", "beta plan", "Slides", "a|b", "Tilbud til ØSTFOLD Bygg", "Vault", "gamma acme")
CATEGORIES = ("Meetings", "Preparation", "Follow-up", "Research", "Idle", "Administration", "")
APPS = ("com.google.Chrome", "", "Signal", "com.1password.x", "us.zoom.xos")


def random_attribution(rng, number, size=1):
    base = utc("2026-12-07T08:00:00") + datetime.timedelta(milliseconds=rng.randrange(3 * 86_400_000))
    step = rng.choice((1, 250, 1000, MINUTE_MS))
    span = 6 * 60 * MINUTE_MS * size

    def spot():
        return rng.randrange(span // step) * step

    def app():
        return rng.choice(APPS) if rng.random() < 0.5 else "com.google.Chrome"

    clients = [
        client("acme-as", "acme.no", rng.choice((0, 100000, 1500)), ["acme"], dealCount=rng.randrange(3)),
        client("beta-as", "beta.no", rng.choice((0, 80000, 2100)), ["beta", "beta plan"]),
        client("gamma-as", "gamma.no", 54321, ["gamma", "Østfold Bygg"]),
    ]
    rng.shuffle(clients)
    intervals = []
    for _ in range(rng.randrange(7 * size)):
        start = spot()
        row = interval(base, 0, 0, rng.choice(CATEGORIES), rng.choice(LABELS))
        row["startMs"] += start
        row["endMs"] += start + rng.randrange(-1, 90) * MINUTE_MS + rng.randrange(1000 // step + 1) * step
        row.update(source=rng.choice(("reported", "observed")), app=app(), browserHost=rng.choice(HOSTS))
        row["hostRedacted"] = rng.random() < 0.05
        intervals.append(row)
    activities = []
    for _ in range(rng.randrange(5 * size)):
        start = spot() / MINUTE_MS
        row = activity(base, start, start + rng.randrange(1, 60), app(), "", rng.choice(LABELS), rng.choice(CATEGORIES))
        row["browserHost"] = rng.choice(HOSTS)
        activities.append(row)
    entries = []
    for i in range(rng.randrange(3 * size)):
        row = {"id": i + 1, "start": rfc3339(base, spot()), "description": rng.choice(LABELS)}
        row["duration"] = -1 if rng.random() < 0.1 else rng.randrange(7200)
        row["project_id"] = rng.choice((None, 1, 2, 99))
        entries.append(row)
    meetings = []
    for i in range(rng.randrange(5 * size)):
        start = rng.randrange(-30, 400 * size)
        row = meeting(base, start, start + rng.randrange(0, 90), f"m{i}", rng.choice(LABELS))
        row.update(internal=rng.random() < 0.25, cancelled=rng.random() < 0.1)
        row["clientKey"] = rng.choice(("", "", "acme-as", "beta-as", "unknown-as"))
        row["attendeeDomains"] = rng.choice(([], ["hotel.no", "beta.no"], ["mail.gamma.no"]))
        meetings.append(row)
    data = {
        "now": rfc3339(base, 5 * 60 * MINUTE_MS * size + rng.randrange(1000)),
        "activities": activities,
        "toggl": {
            "entries": entries,
            "projects": [
                {"id": 1, "name": "Website", "client_name": "Acme AS"},
                {"id": 2, "name": "Gamma ads", "client_name": ""},
            ],
        },
    }
    if rng.random() < 0.9:
        data["feed"] = feed(intervals, revision=rng.randrange(4), participantApproved=rng.random() < 0.5)
    if rng.random() < 0.95:
        data["context"] = context(clients, meetings, hourlyCostNok=rng.choice((0, 1450, 1233.33)))
    if rng.random() < 0.2:
        data["hourlyCostNok"] = 999.5
    return Case(f"random attribution {number}", "attribute", data)


def random_redact(rng, count):
    base = utc("2026-12-12T10:00:00")
    pieces = (
        "www.",
        "acme",
        ".",
        "no",
        "login",
        "mail.google.com",
        ":",
        "/",
        " ",
        "Æ",
        "HTTP://",
        "https://",
        "slack.com",
        "?",
        "#",
        "\t",
        "\\",
        "@",
        "%6d",
        "%",
    )
    rows = []
    for _ in range(count):
        host = "".join(rng.choice(pieces) for _ in range(rng.randrange(8)))
        app = rng.choice(APPS) + rng.choice(("", ".x", " "))
        extra = {"hostRedacted": True} if rng.random() < 0.1 else {}
        rows.append(
            activity(base, 0, rng.randrange(1, 9), app, host, rng.choice(LABELS), rng.choice(CATEGORIES), **extra)
        )
    return Case(f"random activities ({count})", "redact", rows)


# ---------------------------------------------------------------------------
# Differences the port makes on purpose


def is_host_letter(char):
    """Whether this is a Latin, Greek or Cyrillic letter that browsers keep as it is in a host."""
    code = ord(char)
    return (
        (0xC0 <= code < 0x250 or 0x386 <= code < 0x3CF or 0x400 <= code < 0x530 or 0x1E00 <= code < 0x1F00)
        and unicodedata.category(char)[0] == "L"
        and unicodedata.normalize("NFKC", char.lower()) == unicodedata.normalize("NFC", char.lower())
    )


def is_punycode(text):
    """Whether `text`, a label after its "xn--", stands for a name with a letter outside ASCII."""
    if text.rfind("-") == 0:
        return False
    try:
        name = text.encode("ascii").decode("punycode")
    except (UnicodeError, OverflowError):
        return False
    return not name.isascii() and all(c.isascii() or (is_host_letter(c) and c == c.lower()) for c in name)


def is_ip(kind, text):
    try:
        return bool(kind(text))
    except ValueError:
        return False


def safe_host(raw):
    """The host Blood should see in `raw`, "" when there is none, or None when it must hide the row.

    Written apart from redaction.blood, so that a mistake there shows up as a difference.
    """
    text = raw.strip(" \t\r\n")
    if not text:
        return ""
    match = re.match(r"([^:/\\?#@\[%]+):([/\\]*)", text)
    raw_scheme = match.group(1) if match else ""
    ascii_scheme = raw_scheme.lower() if raw_scheme.isascii() else ""
    in_file = bool(match) and ascii_scheme == "file"
    if match:
        web = ascii_scheme in ("http", "https", "ws", "wss", "ftp", "file")
        if len(match.group(2)) == 2:
            if not re.fullmatch(r"[A-Za-z][A-Za-z0-9+.-]*", raw_scheme):
                return None
            text = text[match.end() :]
        elif web or match.group(2)[2:]:
            return None
    _, user, authority = re.split(r"[/\\?#]", text)[0].rpartition("@")
    match = re.fullmatch(r"(\[[0-9A-Fa-f:.]+\]|[^:\[]+)(?::0*([0-9]{1,5}))?", authority)
    if not match or int(match.group(2) or 0) > 65535 or (in_file and (user or match.group(2))):
        return None
    if match.group(1).startswith("["):
        return "" if is_ip(ipaddress.IPv6Address, match.group(1)[1:-1]) else None
    if re.search(r"%(?![0-9A-Fa-f]{2})", match.group(1)):
        return None
    try:
        host = urllib.parse.unquote(match.group(1), errors="strict")
    except UnicodeDecodeError:
        return None
    # The Kelvin and Angstrom signs are a "k" and an "å" everywhere, also in Go.
    host = host.replace("\u212a", "k").replace("\u212b", "å")
    if not all(re.match(r"[\w.-]", c) if c.isascii() else is_host_letter(c) for c in host):
        return None
    labels = (host[:-1] if host.endswith(".") else host).lower().split(".")
    if re.fullmatch(r"[0-9]+|0x[0-9a-f]*", labels[-1]) and not is_ip(ipaddress.IPv4Address, ".".join(labels)):
        return None
    if not all(is_punycode(label[4:]) for label in labels if label.startswith("xn--")):
        return None
    return host


def for_go(case):
    """The same case with Blood's stricter privacy rules already applied to every activity.

    Go gets this version and Blood gets the raw one, so both must still give the same answer.
    `known_differences` shows what Go does with the raw rows.
    """
    data = copy.deepcopy(case.data)
    if case.kind == "redact":
        rows = data
    elif case.kind == "attribute":
        rows = (data.get("feed") or {}).get("intervals", []) + data.get("activities", [])
    else:
        rows = []
    for row in rows:
        host = safe_host(row.get("browserHost", ""))
        if row.get("hostRedacted") or host is None:
            if not row.get("hostRedacted") or row["label"] != PRIVATE_APP:
                row["label"] = REDACTED_BROWSER
            row["hostRedacted"] = True
            host = ""
        row["browserHost"] = host
    return Case(case.name, case.kind, data, go_kind=case.go_kind)


def known_differences():
    """(what, case, how to read the answer, what Go says, what Blood says)"""
    base = utc("2026-12-12T10:00:00")
    secret = "https://me:s3cret@mail.google.com/inbox"
    row = [activity(base, 0, 30, "Chrome", secret, "Offer to Acme", "Research")]
    yield (
        "credentials before a sensitive host: Go keeps the page title",
        Case("userinfo", "redact", row),
        lambda out: out[0]["label"],
        "Offer to Acme",
        "Redacted browser activity",
    )
    row = [activity(base, 0, 30, "Chrome", "https://ghp.token@example.com/", "x", "Research")]
    yield (
        "a user name in the URL: Go keeps it as part of the host",
        Case("username", "redact", row),
        lambda out: out[0]["browserHost"],
        "ghp.token@example.com",
        "example.com",
    )
    for what, host in (
        ("an escaped letter in a sensitive host", "https://%6dail.google.com/path"),
        ("a backslash after a sensitive host", "https://mail.google.com\\path"),
        ("a port that no browser accepts", "https://example.com:65536"),
        ("a non-breaking space after the host", "https://example.com\u00a0"),
    ):
        row = [activity(base, 0, 30, "Chrome", host, "Offer to Acme", "Research")]
        yield (
            what + ": Go keeps the page title",
            Case("spelling", "redact", row),
            lambda out: (out[0].get("browserHost", ""), out[0]["label"]),
            (host.split("/")[2].split(":")[0].strip(), "Offer to Acme"),
            ("", REDACTED_BROWSER),
        )
    row = activity(base, 0, 30, "Chrome", "acme.no", "Offer to Acme", "Research", hostRedacted=True)
    yield (
        "a row marked hostRedacted that still has a host and a title: Go keeps both",
        Case("marked", "redact", [row]),
        lambda out: (out[0].get("browserHost", ""), out[0]["label"]),
        ("acme.no", "Offer to Acme"),
        ("", REDACTED_BROWSER),
    )
    yield (
        "the same row in a report: Go shows the title as redacted_private_context",
        Case("marked", "attribute", {"now": rfc3339(base, HOUR * 1000), "activities": [row]}),
        lambda out: (out["unattributed"][0]["label"], out["unattributed"][0]["reason"]),
        ("Offer to Acme", "redacted_private_context"),
        (REDACTED_BROWSER, "redacted_private_context"),
    )
    entries = [{"id": 1, "start": "2009-11-01T02:30:00Z", "duration": 3660}]
    yield (
        "61 minutes in America/St_Johns while 31 October comes back: Go puts them all on 1 November",
        Case(
            "rollback", "split-day", {"timezone": "America/St_Johns", "now": "2009-11-01T12:00:00Z", "entries": entries}
        ),
        lambda out: [d["seconds"] for d in out["days"][-2:]],
        [0, 3660],
        [3540, 120],
    )
    entries = [{"id": 1, "start": "2009-11-01T02:30:59.9Z", "duration": 3600}]
    yield (
        "the same hour from a fraction of a second: Go has one segment, and Blood's 0 + 60 make its total",
        Case(
            "fraction", "split-day", {"timezone": "America/St_Johns", "now": "2009-11-01T12:00:00Z", "entries": entries}
        ),
        lambda out: (
            out["days"][-1]["seconds"],
            [s["countedSeconds"] for s in out["entries"][0]["segments"] if s["day"] == "2009-11-01"],
        ),
        (3600, [3600]),
        (60, [0, 60]),
    )
    for zone, start, now, what, want_go in (
        ("Africa/Cairo", "2026-04-23T10:00:00Z", "2026-04-26T10:00:00Z", "counts one hour twice", 49),
        ("America/Havana", "2026-03-07T15:00:00Z", "2026-03-10T15:00:00Z", "drops one hour", 47),
    ):
        entries = [{"id": 1, "start": start, "duration": 48 * HOUR}]
        yield (
            f"48 hours in {zone} over a day that starts at 01:00: Go {what}",
            Case(zone, "split-day", {"timezone": zone, "now": now, "entries": entries}),
            lambda out: sum(d["seconds"] for d in out["days"]) // HOUR,
            want_go,
            48,
        )


# ---------------------------------------------------------------------------
# Running both sides


def child_env(work):
    """The environment for every Go process, which may write only inside `work`.

    That includes the module cache, since Go unpacks modules and creates lock files in it.
    -modcacherw lets the directory be deleted afterwards, since Go otherwise makes it read-only.
    """
    env = dict(os.environ)
    env.update(
        GOENV="off",
        GOFLAGS="-mod=readonly -modcacherw",
        GOPROXY="off",
        GOTOOLCHAIN="local",
    )
    for name, folder in (
        ("TMPDIR", "tmp"),
        ("GOTMPDIR", "go-tmp"),
        ("GOCACHE", "go-cache"),
        ("GOPATH", "go-path"),
        ("GOMODCACHE", "gomodcache"),
        ("HOME", "home"),
        ("XDG_CACHE_HOME", "home/.cache"),
        ("XDG_CONFIG_HOME", "home/.config"),
    ):
        path = work / folder
        path.mkdir(parents=True, exist_ok=True)
        env[name] = str(path)
    return env


def caller_modcache(go):
    """Resolves the caller's module cache through `go env GOMODCACHE`, including any `GOENV` file."""
    result = subprocess.run([go, "env", "GOMODCACHE"], capture_output=True, text=True, check=False)
    out = result.stdout.rstrip("\r\n")
    if result.returncode == 0 and out:
        return Path(out)
    gopath = os.environ.get("GOPATH", "").split(os.pathsep)[0] or str(Path.home() / "go")
    return Path(os.environ.get("GOMODCACHE") or Path(gopath) / "pkg/mod")


def seed_module_cache(go, go_sum, target):
    """Copies the downloads that `go_sum` lists from the caller's module cache to `target`.

    Go unpacks them there and checks them against go.sum. The caller's cache is only read.
    """
    source = caller_modcache(go)
    for line in go_sum.read_text(encoding="utf-8").splitlines():
        module, version, _ = line.split()
        only_mod = version.endswith("/go.mod")
        # The cache writes an upper-case letter as "!" and the lower-case one.
        folder, name = (
            re.sub("[A-Z]", lambda m: "!" + m.group().lower(), text) for text in (module, version.split("/")[0])
        )
        folder = Path("cache/download") / folder / "@v"
        for suffix in (".mod",) if only_mod else (".info", ".zip"):
            # copyfile leaves the permissions behind, so a read-only source is no problem.
            if (source / folder / (name + suffix)).is_file():
                (target / folder).mkdir(parents=True, exist_ok=True)
                shutil.copyfile(str(source / folder / (name + suffix)), str(target / folder / (name + suffix)))
    return source


def find_go(explicit):
    if explicit:
        # Not resolve(): a version manager's shim works only under its own name.
        found = shutil.which(os.path.expanduser(explicit))
        if not found:
            raise SystemExit(f"{explicit} not found")
        return os.path.abspath(found)
    pinned = Path.home() / ".local/share/mise/installs/go" / GO_VERSION / "bin/go"
    for candidate in (str(pinned) if pinned.is_file() else None, shutil.which("go")):
        if candidate:
            return candidate
    raise SystemExit("Go not found; pass --go")


def find_blood(explicit):
    # An absolute path, since subprocess looks a bare name up in PATH.
    path = (Path(explicit).expanduser() if explicit else Path.home() / ".local/bin/tempo-blood").resolve()
    if not path.is_file():
        raise SystemExit(f"{path} not found; build it first (see README.md) or pass --binary")
    return str(path)


def build_harness(go, work):
    source = Path(__file__).resolve().parents[1] / "src"
    package = work / "go"
    package.mkdir()
    for path in sorted(source.iterdir()):
        if path.name in ("go.mod", "go.sum") or (path.suffix == ".go" and not path.name.endswith("_test.go")):
            shutil.copyfile(str(path), str(package / path.name))
    (package / "parity_test.go").write_text(HARNESS, encoding="utf-8")
    binary = work / "go-harness"
    env = child_env(work)
    modules = seed_module_cache(go, package / "go.sum", Path(env["GOMODCACHE"]))
    command = [go, "test", "-c", "-buildvcs=false", "-trimpath", "-o", str(binary), "."]
    result = subprocess.run(command, cwd=str(package), env=env, capture_output=True, text=True, check=False)
    if result.returncode:
        raise SystemExit(
            f"cannot build the Go harness (are the modules in src/go.sum downloaded to {modules}?):\n"
            + result.stdout
            + result.stderr
        )
    return binary


def run_go(harness, work, cases, once=False):
    source, target = work / "cases.json", work / "answers.json"
    source.write_text(json.dumps([{"kind": c.go_kind, "input": c.data} for c in cases]), encoding="utf-8")
    env = dict(child_env(work), PARITY_IN=str(source), PARITY_OUT=str(target))
    if once:
        env["PARITY_ONCE"] = "1"
    result = subprocess.run(
        [str(harness), "-test.run", "^TestParity$"], env=env, capture_output=True, text=True, check=False
    )
    if result.returncode:
        raise SystemExit("the Go harness failed:\n" + result.stdout + result.stderr)
    return json.loads(target.read_text(encoding="utf-8"))


def run_blood(binary, case):
    text = json.dumps(case.data)
    result = subprocess.run(
        [binary, case.kind], input=text, capture_output=True, text=True, encoding="utf-8", check=False
    )
    if result.returncode:
        raise SystemExit(f"tempo-blood failed on {case.name}: {result.stderr.strip()}")
    return json.loads(result.stdout)


def first_difference(want, got, path=""):
    if isinstance(want, dict) and isinstance(got, dict):
        for key in sorted(set(want) | set(got)):
            if want.get(key) != got.get(key) or (key in want) != (key in got):
                return first_difference(want.get(key), got.get(key), path + "." + key)
    if isinstance(want, list) and isinstance(got, list) and len(want) == len(got):
        for i, (a, b) in enumerate(zip(want, got)):
            if a != b:
                return first_difference(a, b, f"{path}[{i}]")
    return f"{path or '(all)'}: go={json.dumps(want)[:160]} blood={json.dumps(got)[:160]}"


def compare(cases, answers, binary):
    failures = []
    several = 0
    for case, variants in zip(cases, answers):
        got = run_blood(binary, case)
        several += len(variants) > 1
        if got not in variants:
            failures.append(f"{case.name}\n      {first_difference(variants[0], got)}")
    return failures, several


def median_ms(runs, action):
    action()
    samples = []
    for _ in range(runs):
        start = time.perf_counter()
        action()
        samples.append((time.perf_counter() - start) * 1000)
    return statistics.median(samples)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--binary", help="path to tempo-blood (default ~/.local/bin/tempo-blood)")
    parser.add_argument("--go", help="path to the go command")
    parser.add_argument("--seed", type=int, default=20261231, help="seed for the random cases")
    parser.add_argument("--random", type=int, default=250, help="random split and attribution cases of each kind")
    parser.add_argument("--runs", type=int, default=15, help="timed runs per program")
    args = parser.parse_args(argv)
    binary = find_blood(args.binary)
    go = find_go(args.go)
    rng = random.Random(args.seed)

    groups = [
        ("Go test cases: days", list(split_fixtures())),
        ("Go test cases: attribution", list(attribution_fixtures())),
        ("Privacy rules", list(redact_fixtures()) + [random_redact(rng, 300)]),
        ("Random days", [random_split(rng, i) for i in range(args.random)]),
        ("Random attribution", [random_attribution(rng, i) for i in range(args.random)]),
    ]
    tmp_root = Path(os.environ.get("TMPDIR") or Path.home() / ".cache/tmp").resolve()
    tmp_root.mkdir(parents=True, exist_ok=True)
    failed = 0
    with tempfile.TemporaryDirectory(prefix="tempo-blood-compare-", dir=str(tmp_root)) as tmp:
        work = Path(tmp)
        harness = build_harness(go, work)
        for title, cases in groups:
            failures, several = compare(cases, run_go(harness, work, [for_go(c) for c in cases]), binary)
            failed += len(failures)
            note = f" ({several} where Go itself gives several answers)" if several else ""
            print(f"{title:<28} {len(cases) - len(failures)} of {len(cases)} equal{note}")
            for item in failures[:5]:
                print("    " + item)

        print("\nDifferences on purpose, where Go is wrong or leaks:")
        for what, case, read, want_go, want_blood in known_differences():
            got_go = read(run_go(harness, work, [case])[0][0])
            got_blood = read(run_blood(binary, case))
            as_documented = got_go == want_go and got_blood == want_blood
            failed += not as_documented
            state = "as documented" if as_documented else "CHANGED, update README.md"
            print(f"  {what}\n      go={got_go!r} blood={got_blood!r} ({state})")

        large = random_attribution(random.Random(args.seed), 0, size=60)
        empty = copy.deepcopy(large)
        empty.data = {"now": large.data["now"]}
        print(f"\nMedian wall time of a whole process, {args.runs} runs:")
        size = f"{len(json.dumps(large.data)) // 1024} KB of activity"
        for label, case in (("empty report", empty), (size, large)):
            blood_ms = median_ms(args.runs, lambda case=case: run_blood(binary, case))
            go_ms = median_ms(args.runs, lambda case=case: run_go(harness, work, [case], once=True))
            print(f"  {label:<22} blood {blood_ms:7.1f} ms   go harness {go_ms:7.1f} ms")

    print("\nPARITY: " + (f"{failed} case(s) differ" if failed else "OK"))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
