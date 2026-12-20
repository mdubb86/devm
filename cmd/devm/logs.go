package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/logstore"
	"github.com/mdubb86/devm/internal/termsafe"
)

const (
	logsDefaultLines = 100
	logsPoll         = 250 * time.Millisecond
	logsTimeLayout   = "2006-01-02 15:04:05.000"
)

// logPlaces is where `devm logs` reads: the root of the user's stores,
// the root helper's root of stores, and the group whose members may
// read the helper's.
type logPlaces struct {
	StoreRoot  string
	HelperRoot string
	Group      string
}

// roots are the roots of stores that may hold a record from one of
// sources (empty: any). The helper's root holds only helper records, so
// it is left out when they are not wanted, and an unreadable one never
// stops reading the others.
func (p logPlaces) roots(sources []string) []string {
	if len(sources) == 0 || slices.Contains(sources, daemonlog.SourceHelper) {
		return []string{p.StoreRoot, p.HelperRoot}
	}
	return []string{p.StoreRoot}
}

// explain turns the helper root being unreadable into what to do about
// it. install adds the user to the group, which takes effect only in a
// login session started after that.
func (p logPlaces) explain(err error) error {
	var re *logstore.RootError
	if !errors.As(err, &re) || re.Root != p.HelperRoot || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return fmt.Errorf("can't read the root helper's logs in %s: permission denied. "+
		"devm install added you to the %s group, which takes effect in a new login session "+
		"(log out and back in). Meanwhile, read the other sources with --source, "+
		"e.g. --source %s", p.HelperRoot, p.Group, daemonlog.SourceDaemon)
}

// newLogsCmd builds `devm logs`, reading every store under the roots
// places names. It reads the files directly, so it works with the
// daemon down and skips the daemon drift check.
func newLogsCmd(places func() logPlaces) *cobra.Command {
	var (
		lines    int
		since    string
		follow   bool
		projects []string
		sources  []string
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show devm's logs",
		Long: fmt.Sprintf(`Print devm's log records, oldest first: the last 100 by default, the
last N with --lines, or every record from a time on with --since. -f
keeps printing new records as they are written.

Records from every source are merged by time; --source picks some:
%s (the devm service), %s, %s, %s, %s and %s
(the root helper). --project picks one project's records.

--since takes 30m, 2h or 1d (that long ago), HH:MM (today) or
YYYY-MM-DD HH:MM, in local time.`,
			daemonlog.SourceDaemon, daemonlog.SourceVM, daemonlog.SourceSoftnet,
			daemonlog.SourceIronProxy, daemonlog.SourceMutagen, daemonlog.SourceHelper),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if cmd.Flags().Changed("lines") && cmd.Flags().Changed("since") {
				return errors.New("--lines and --since can't be used together")
			}
			if lines < 0 {
				return errors.New("--lines must be 0 or more")
			}
			keep := logsFilter(projects, sources)
			p := places()
			roots := p.roots(sources)

			var records []logstore.Record
			var cur logstore.Cursor
			var err error
			if cmd.Flags().Changed("since") {
				t, perr := parseSince(since, time.Now())
				if perr != nil {
					return perr
				}
				records, cur, err = logstore.SinceAll(roots, t, keep)
			} else {
				records, cur, err = logstore.TailAll(roots, lines, keep)
			}
			if errors.Is(err, logstore.ErrNoStore) {
				return fmt.Errorf("no logs yet in %s: devm has not written any", strings.Join(roots, " or "))
			}
			if err != nil {
				return p.explain(err)
			}

			out := cmd.OutOrStdout()
			emit := func(r logstore.Record) error { return printRecord(out, r, asJSON) }
			for _, r := range records {
				if err := emit(r); err != nil {
					return quietOnClosedPipe(err)
				}
			}
			if !follow {
				return nil
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return p.explain(quietOnClosedPipe(logstore.FollowAll(ctx, roots, cur, keep, logsPoll, emit)))
		},
	}
	f := cmd.Flags()
	f.IntVar(&lines, "lines", logsDefaultLines, "Print the last N records")
	f.StringVar(&since, "since", "", "Print records from this time on: 30m, 2h, 1d, HH:MM or YYYY-MM-DD HH:MM")
	f.BoolVarP(&follow, "follow", "f", false, "Keep printing new records as they are written")
	f.StringArrayVar(&projects, "project", nil, "Only records for this project (repeatable)")
	f.StringArrayVar(&sources, "source", nil, "Only records from this source (repeatable)")
	f.BoolVar(&asJSON, "json", false, "Print each record as the JSON line it is stored as")
	return cmd
}

// logsFilter accepts records whose project is one of projects and whose
// source is one of sources; an empty list accepts any. nil when both
// are empty, so the reader skips the call.
func logsFilter(projects, sources []string) func(logstore.Record) bool {
	if len(projects) == 0 && len(sources) == 0 {
		return nil
	}
	return func(r logstore.Record) bool {
		return (len(projects) == 0 || slices.Contains(projects, r.Project)) &&
			(len(sources) == 0 || slices.Contains(sources, r.Source))
	}
}

// quietOnClosedPipe treats a closed stdout (`devm logs | head` after
// head exits) as the reader being done: main ignores SIGPIPE, so the
// write returns EPIPE instead of killing devm.
func quietOnClosedPipe(err error) error {
	if errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}

func printRecord(w io.Writer, r logstore.Record, asJSON bool) error {
	var err error
	if asJSON {
		_, err = fmt.Fprintf(w, "%s\n", r.Raw)
	} else {
		_, err = fmt.Fprintln(w, formatRecord(r))
	}
	return err
}

// formatRecord renders r for a terminal: local time, level, source,
// project, message, then any other attributes sorted by key, then the
// stack indented. Records carry text the guest wrote, so control and
// escape characters are shown, not acted on.
func formatRecord(r logstore.Record) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %-5s %s", r.Time.Local().Format(logsTimeLayout), r.Level, r.Source)
	if r.Project != "" {
		b.WriteString(" " + r.Project)
	}
	b.WriteString(": " + r.Msg)
	keys := make([]string, 0, len(r.Attrs))
	for k := range r.Attrs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, " %s=%s", k, attrValue(r.Attrs[k]))
	}
	if r.Stack != "" {
		for _, line := range strings.Split(strings.TrimSuffix(r.Stack, "\n"), "\n") {
			b.WriteString("\n    " + line)
		}
	}
	return termsafe.String(b.String())
}

// attrValue prints a string bare and anything else as compact JSON.
func attrValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	// v was decoded from JSON, so it always encodes; a failure means
	// Record.Attrs holds something no decoder produced.
	if err := enc.Encode(v); err != nil {
		panic(fmt.Sprintf("logs: encode attribute %#v: %v", v, err))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

var (
	sinceAgo      = regexp.MustCompile(`^([0-9]+)([mhd])$`)
	sinceClock    = regexp.MustCompile(`^[0-9]{2}:[0-9]{2}$`)
	sinceDateTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}$`)
	sinceUnits    = map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}
)

// parseSince turns a --since value into a time, relative to now and in
// now's location.
func parseSince(s string, now time.Time) (time.Time, error) {
	usage := fmt.Errorf("--since %q: use 30m, 2h, 1d, HH:MM or YYYY-MM-DD HH:MM", s)
	var t time.Time
	switch {
	case sinceAgo.MatchString(s):
		m := sinceAgo.FindStringSubmatch(s)
		unit := sinceUnits[m[2]]
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || n > math.MaxInt64/int64(unit) {
			return time.Time{}, usage
		}
		t = now.Add(-time.Duration(n) * unit)
	case sinceClock.MatchString(s):
		c, err := time.ParseInLocation("15:04", s, now.Location())
		if err != nil {
			return time.Time{}, usage
		}
		t = time.Date(now.Year(), now.Month(), now.Day(), c.Hour(), c.Minute(), 0, 0, now.Location())
	case sinceDateTime.MatchString(s):
		var err error
		if t, err = time.ParseInLocation("2006-01-02 15:04", s, now.Location()); err != nil {
			return time.Time{}, usage
		}
	default:
		return time.Time{}, usage
	}
	if t.After(now) {
		return time.Time{}, fmt.Errorf("--since %q is in the future", s)
	}
	return t, nil
}

func init() {
	rootCmd.AddCommand(newLogsCmd(func() logPlaces {
		return logPlaces{StoreRoot: cfg.LogStoreRoot(), HelperRoot: cfg.HelperLogRoot(), Group: cfg.GroupName()}
	}))
}
