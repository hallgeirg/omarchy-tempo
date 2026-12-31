# Tempo core in Blood

This is a pilot. It ports the pure parts of Tempo's Go code to [Blood](https://github.com/anomalyco/blood) 0.0.26 and compares the two on the same input. Tempo does not use it. Nothing outside this directory changed.

## What was ported

| File | Ported from | What it does |
|---|---|---|
| [core.blood](core.blood) | `src/core.go` | Time entries, local day boundaries, seven-day and week totals, merging of synced entries |
| [redaction.blood](redaction.blood) | `src/attribution.go` | Privacy rules for apps, hosts, URLs and titles |
| [attribution.blood](attribution.blood) | `src/attribution.go` | `ComputeAttribution`: one timeline from Workweek, local activity, Toggl and calendar, with client matching and margins |
| [main.blood](main.blood) | new | The `tempo-blood` command, JSON in and JSON out |

These parts stay in Go and QML: the terminal interface, the Quickshell widget, Hyprland IPC, operating system process hooks, the Toggl and Startside HTTP clients, the cache files and the CSV export. The search in `src/projects.go` belongs to the terminal interface and was not ported.

## Why Blood fits this code

**The compiler limits what the program can reach.** [package.blood](package.blood) sets `caps: [.Fs, .Clock, .Env, .Stdio]`. If someone makes `main` need `std.sys.Net` or `std.sys.Process`, `blood check` refuses the package. The privacy function `sanitize` declares no access at all, so it cannot read a file or a clock either.

This does not prove that the privacy rules are right. `.Fs` also covers writing, and `.Stdio` prints the report. The tests check the rules.

**Properties are tested on random input.** [tempo_tests.blood](tempo_tests.blood) uses `verify.property` for these:

- Splitting an entry at local midnight keeps every nanosecond. No segment is empty, and each one stays on one local date. The zones include Oslo, Cairo, Havana and Lord Howe.
- A redacted activity never shows its host, title, path or token, and redacting it again changes nothing.
- Attributed, unattributed, internal and idle seconds add up to the covered time, rounded once. The covered time is counted separately in the test.

## Commands

Run these in `blood-tempo/`:

```sh
blood check --all-errors
blood test
blood build blood_tempo.main -o ~/.local/bin/tempo-blood
tempo-blood selftest
python3 compare_with_go.py
```

Blood warns that Clang 23.1.5 can miscompile vectorized loops at `-O2` and `-O3`. Run `compare_with_go.py` against every release build, or build with `--dev`.

Each command reads a file or standard input:

```sh
echo '{"timezone":"Europe/Oslo","now":"2026-10-26T09:00:00Z","entries":[{"id":1,"start":"2026-10-24T22:00:00Z","duration":93600}]}' | tempo-blood split-day
echo '{"app":"Chrome","browserHost":"https://mail.google.com/","label":"Offer"}' | tempo-blood redact
tempo-blood attribute input.json
```

`attribute` reads `{ now, feed, activities, toggl, context, hourlyCostNok }`. `feed` and `context` are the Workweek and Startside contracts that Go reads, and `toggl` is Tempo's `snapshot.json`. Every part may be left out. Without `now`, the command uses the clock.

The exit status is 0 for an answer, 1 for a failed selftest and 2 for unusable input. Error messages never repeat activity data.

## Comparison with Go

[compare_with_go.py](compare_with_go.py) copies `src/` to a temporary directory, adds a test program there, and runs both sides. It needs Go 1.26 and the modules in `go.sum`.

Results on omarchy-pro on 31 December 2026, against the release build:

| Cases | Equal |
|---|---|
| Days, from the Go tests | 5 of 5 |
| Attribution, from the Go tests and the demo report | 7 of 7 |
| Privacy rules, 3 lists with 331 activities | 3 of 3 |
| Random days in six time zones | 250 of 250 |
| Random attribution | 250 of 250 |

The median process took 12.9 ms for 63 KB of activity in Blood, and 94.6 ms in the Go test program. Other jobs were running on the machine. The Go figure includes starting Go's test runner and the terminal libraries, which alone took 91.5 ms. It is not the speed of the shipped `tempo` command.

## Where the two differ on purpose

The script checks each of the first three and fails if either side changes.

1. **A password in a URL.** Go cuts a host at the first colon. For `https://me:token@mail.google.com` it finds no host, so it keeps the page title. Blood drops everything before `@` first and redacts the activity.
2. **A user name in a URL.** For `https://name.token@example.com` Go stores `name.token@example.com` as the host. Blood stores `example.com`.
3. **Days without a midnight.** In Cairo and Havana, summer time starts at 00:00. For an entry of 48 hours over that day, Go's daily totals add up to 49 hours in Cairo and 47 in Havana. Blood starts the day at 01:00 and gets 48. Oslo is not affected.
4. **Ties.** Go sorts over maps, so two buckets of equal length and name can swap places between runs. Blood always gives the same order.
5. **Input.** Blood wants the exact JSON field names and refuses dates and durations that would overflow. Go ignores case and wraps around.

## Known limits

- Both versions cut each day to whole seconds. An entry that starts on a fraction of a second can lose up to one second at each midnight in the daily totals. `split-day` also gives the exact `durationNs`.
- Both versions trust the label of an activity that arrives with `hostRedacted: true`, and neither looks for host names inside labels.
- `std` has no Unicode case tables. The port lowers Latin, Greek and Cyrillic letters itself.
