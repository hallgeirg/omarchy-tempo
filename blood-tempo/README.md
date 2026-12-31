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

- Splitting an entry where the local date changes keeps every nanosecond. No segment is empty. The test reads the date inside each segment every ten minutes, at random points and around each change of the clocks, and it must stay the same. The zones include Oslo, Cairo, Havana, St. John's and Apia.
- For every date in the seven days, the seconds shown for the segments add up to the daily total. The test includes start times with fractions of a second and the hour that St. John's goes through twice.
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

The input must be one JSON document with nothing but white space after it. `hourlyCostNok` must be from 0 to 1,000,000, and `amountNok` at most 1,000,000,000,000 above or below zero.

The exit status is 0 for an answer, 1 for a failed selftest and 2 for unusable input. An error message names the field and the format it must have. It never repeats a value, a path or an argument.

## Comparison with Go

[compare_with_go.py](compare_with_go.py) copies `src/` to a temporary directory under `$TMPDIR`, or `~/.cache/tmp` when that is unset. It adds a test program there and runs both sides. Go's build cache, module cache and temporary files stay in that directory too. The script needs Go 1.26 and the modules in `go.sum`, which must be in your module cache already. Run `go mod download` in `src/` if they are not. The script copies the downloads it needs from your module cache and never writes there.

Blood hides more than Go does. For the parity cases, the script applies Blood's stricter privacy rules to Go's copy of the input first, with its own Python version of them. Blood gets the input unchanged. Both must then give the same answer.

Results on omarchy-pro on 31 December 2026, against the release build:

| Cases | Equal |
|---|---|
| Days, from the Go tests | 5 of 5 |
| Attribution, from the Go tests and the demo report | 7 of 7 |
| Privacy rules, 3 lists with 405 activities | 3 of 3 |
| Random days in six time zones | 250 of 250 |
| Random attribution | 250 of 250 |

The median process took 11.6 ms for 63 KB of activity in Blood, and 33.1 ms in the Go test program. Other jobs were running on the machine, and the times vary between runs. The Go figure includes starting Go's test runner and the terminal libraries, which took 13.6 ms with an empty report. It is not the speed of the shipped `tempo` command.

## Where the two differ on purpose

The script checks numbers 1 to 5 and fails if either side changes.

1. **A password in a URL.** Go cuts a host at the first colon. For `https://me:token@mail.google.com` it finds no host, so it keeps the page title. Blood drops everything before `@` first and redacts the activity.
2. **A user name in a URL.** For `https://name.token@example.com` Go stores `name.token@example.com` as the host. Blood stores `example.com`.
3. **Other ways to write a host.** Go misses `https://%6dail.google.com/path` and `https://mail.google.com\path`. Blood decodes the `%` escapes and ends the host at `\`, as a browser does, before it reads the list. When it can't read a host safely, it clears the host and redacts the title. That covers broken escapes, white space, control characters, missing or extra slashes, ports that aren't numbers from 0 to 65535, and invalid IPv4, IPv6 and `xn--` names. It also covers a user name or a port in a `file:` URL.
4. **Activities marked `hostRedacted: true`.** Go keeps the host and the label they arrive with, and shows the label in the report. Blood always clears the host. It keeps the label only when it is `Private app` or `Redacted browser activity`, and otherwise writes `Redacted browser activity`.
5. **Days without a midnight, or with two.** In Cairo and Havana, summer time starts at 00:00. For an entry of 48 hours over that day, Go's daily totals add up to 49 hours in Cairo and 47 in Havana. Blood starts the day at 01:00 and gets 48. In St. John's in 2009, the clocks went from 00:01 on 1 November back to 23:01 on 31 October. Go counts that hour on 1 November. Blood counts 59 minutes of it on 31 October. 1 November then has two segments in `split-day`. Their `countedSeconds` add up to the daily total, and a second left over from rounding goes to the segment with the largest fraction. Oslo is not affected.
6. **Ties.** Go sorts over maps, so two buckets of equal length and name can swap places between runs. Blood always gives the same order.
7. **Input.** Blood wants the exact JSON field names. It refuses dates and durations that would overflow, negative hourly costs, and amounts above the limits. Go ignores case, wraps around, and uses the default cost when the cost is negative.

## Known limits

- Both versions cut each day to whole seconds. An entry that starts on a fraction of a second can lose up to one second at each midnight in the daily totals. `split-day` also gives the exact `durationNs`.
- Blood hides some hosts that browsers accept. These are hosts with letters outside the Latin, Greek and Cyrillic alphabets, also when written as `xn--` names, and hosts with combining marks. IPv4 addresses in short, octal or hexadecimal form are hidden too, and so is a host with a colon but no port after it.
- Neither version looks for host names inside the labels of other activities.
- Both versions keep the page title when the host is a name without a dot, such as `localhost`.
- Right after clocks turn back across midnight, the current date is the earlier one. The minutes already spent on the later date appear in the seven days once that date returns.
- `std` has no Unicode case tables. The port lowers Latin, Greek and Cyrillic letters itself.
