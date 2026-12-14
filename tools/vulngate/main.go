// Command vulngate reads the JSON output of govulncheck and decides whether a
// release ships a known vulnerability that has a fix. The release workflow
// runs it over a source scan of cmd/remotemic before GoReleaser publishes, and
// the release-vulncheck workflow over a binary scan of the latest release.
//
// A counted finding with a fixed version blocks (exit 1, an ::error::
// annotation); one without a fix only warns (a ::warning:: annotation). In a
// source scan a finding counts when the code calls the vulnerable symbol; in a
// binary scan every finding counts, since releases are stripped and a stripped
// binary cannot show that a vulnerable symbol is absent. govulncheck's JSON
// mode exits 0 whatever it finds, so this is where the decision is made.
// Output without a config and an SBOM message, or not from a symbol-level
// source or binary scan, fails. govulncheck writes both messages before it
// fetches the vulnerability database, so only its exit status shows that a
// scan finished: run it under set -e, never piped, before calling vulngate.
//
// Usage, from the repository root, with one file per govulncheck -format json
// run, named for its target (linux-amd64.json):
//
//	go run ./tools/vulngate [-summary file] report.json...
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/version"
	"html"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Scan modes vulngate accepts (govulncheck's config.scan_mode).
const (
	modeSource = "source"
	modeBinary = "binary"
)

// Sentinel errors, for errors.Is in tests.
var (
	ErrIncompleteScan  = errors.New("govulncheck output is incomplete")
	ErrUnsupportedScan = errors.New("govulncheck output is not a symbol-level source or binary scan")
	ErrBadFinding      = errors.New("govulncheck finding has no trace or no OSV id")
	ErrFixAvailable    = errors.New("vulnerabilities with a fix")
)

// message mirrors the parts of the govulncheck JSON protocol
// (golang.org/x/vuln/internal/govulncheck) that vulngate reads.
type message struct {
	Config *struct {
		ScanLevel string `json:"scan_level"`
		ScanMode  string `json:"scan_mode"`
	} `json:"config"`
	SBOM *struct {
		GoVersion string `json:"go_version"`
	} `json:"SBOM"`
	OSV *struct {
		ID      string `json:"id"`
		Summary string `json:"summary"`
		Details string `json:"details"`
	} `json:"osv"`
	Finding *struct {
		OSV          string `json:"osv"`
		FixedVersion string `json:"fixed_version"`
		Trace        []struct {
			Module   string `json:"module"`
			Version  string `json:"version"`
			Function string `json:"function"`
		} `json:"trace"`
	} `json:"finding"`
}

// scan is what one input file showed.
type scan struct {
	label, mode, goVersion string
}

func (s scan) String() string {
	return fmt.Sprintf("%s: %s, %s scan", s.label, s.goVersion, s.mode)
}

type key struct{ osv, module string }

// entry is one vulnerability in one module, merged across inputs.
type entry struct {
	key
	found, fixed, summary string
	labels                map[string]bool
}

func (e *entry) fix() string {
	if e.fixed == "" {
		return "no fix yet"
	}
	return "fixed in " + e.fixed
}

func (e *entry) labelList() string {
	return strings.Join(slices.Sorted(maps.Keys(e.labels)), ", ")
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "vulngate:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("vulngate", flag.ContinueOnError)
	summaryPath := fs.String("summary", "", "file to append a Markdown report to (the job summary)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: vulngate [-summary file] report.json [report.json ...]")
	}
	paths := slices.SortedFunc(slices.Values(fs.Args()), func(a, b string) int {
		return strings.Compare(label(a), label(b))
	})

	var scans []scan
	entries := map[key]*entry{}
	for _, p := range paths {
		s, err := read(p, entries)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		scans = append(scans, s)
	}
	sorted := slices.SortedFunc(maps.Values(entries), func(a, b *entry) int {
		if c := strings.Compare(a.osv, b.osv); c != 0 {
			return c
		}
		return strings.Compare(a.module, b.module)
	})

	for _, s := range scans {
		if _, err := fmt.Fprintln(stdout, s); err != nil {
			return err
		}
	}
	var fixed, unfixed []*entry
	for _, e := range sorted {
		kind := "warning"
		if e.fixed != "" {
			kind = "error"
			fixed = append(fixed, e)
		} else {
			unfixed = append(unfixed, e)
		}
		msg := fmt.Sprintf("%s %s %s, %s (%s)", e.osv, e.module, e.found, e.fix(), e.labelList())
		if _, err := fmt.Fprintf(stdout, "::%s::%s\n", kind, escape(msg)); err != nil {
			return err
		}
	}
	if *summaryPath != "" {
		if err := writeSummary(*summaryPath, scans, fixed, unfixed); err != nil {
			return err
		}
	}
	if len(fixed) > 0 {
		return fmt.Errorf("%d %w", len(fixed), ErrFixAvailable)
	}
	return nil
}

// label names an input by its file name without .json.
func label(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".json")
}

// read decodes one govulncheck output and merges its counted findings into
// entries. It decides only after the whole file is read, since the protocol
// promises no message order.
func read(path string, entries map[key]*entry) (scan, error) {
	s := scan{label: label(path)}
	f, err := os.Open(path) //nolint:gosec // a report path the workflow passes
	if err != nil {
		return s, err
	}
	defer func() { _ = f.Close() }()

	var haveConfig, haveSBOM bool
	var level string
	type finding struct {
		key
		found, fixed string
		called       bool
	}
	var findings []finding
	summaries := map[string]string{}
	dec := json.NewDecoder(f)
	for {
		var m message
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return s, err
		}
		switch {
		case m.Config != nil:
			haveConfig, level, s.mode = true, m.Config.ScanLevel, m.Config.ScanMode
		case m.SBOM != nil:
			haveSBOM, s.goVersion = true, m.SBOM.GoVersion
		case m.OSV != nil:
			text := m.OSV.Summary
			if text == "" {
				text, _, _ = strings.Cut(m.OSV.Details, "\n")
			}
			summaries[m.OSV.ID] = text
		case m.Finding != nil:
			if m.Finding.OSV == "" || len(m.Finding.Trace) == 0 {
				return s, ErrBadFinding
			}
			t := m.Finding.Trace[0]
			findings = append(findings, finding{
				key:   key{m.Finding.OSV, t.Module},
				found: t.Version, fixed: m.Finding.FixedVersion,
				called: t.Function != "",
			})
		}
	}
	switch {
	case !haveConfig:
		return s, fmt.Errorf("%w: no config message", ErrIncompleteScan)
	case !haveSBOM:
		return s, fmt.Errorf("%w: no SBOM message", ErrIncompleteScan)
	case level != "symbol":
		return s, fmt.Errorf("%w: scan level %q", ErrUnsupportedScan, level)
	case s.mode != modeSource && s.mode != modeBinary:
		return s, fmt.Errorf("%w: scan mode %q", ErrUnsupportedScan, s.mode)
	case !version.IsValid(s.goVersion):
		return s, fmt.Errorf("%w: Go version %q", ErrUnsupportedScan, s.goVersion)
	}

	for _, f := range findings {
		// A source scan counts what the code calls; a binary scan counts what
		// the binary contains.
		if s.mode == modeSource && !f.called {
			continue
		}
		e := entries[f.key]
		if e == nil {
			e = &entry{key: f.key, found: f.found, summary: summaries[f.osv], labels: map[string]bool{}}
			entries[f.key] = e
		}
		if f.fixed != "" {
			e.fixed = f.fixed
		}
		e.labels[s.label] = true
	}
	return s, nil
}

// escape encodes the characters a workflow command message cannot carry.
func escape(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func writeSummary(path string, scans []scan, fixed, unfixed []*entry) error {
	var b strings.Builder
	b.WriteString("## govulncheck\n\n")
	verb := "present in"
	for _, s := range scans {
		fmt.Fprintf(&b, "- %s\n", s)
		if s.mode == modeSource {
			verb = "called by"
		}
	}
	if len(fixed)+len(unfixed) == 0 {
		fmt.Fprintf(&b, "\nNo known vulnerability is %s the code.\n", verb)
	}
	for _, group := range []struct {
		title   string
		entries []*entry
	}{
		{"Fixed in a newer version (blocking)", fixed},
		{"No fix yet (warning)", unfixed},
	} {
		if len(group.entries) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s\n\n", group.title)
		for _, e := range group.entries {
			text := html.EscapeString(strings.Join(strings.Fields(e.summary), " "))
			fmt.Fprintf(&b, "- [%s](https://pkg.go.dev/vuln/%s): %s %s, %s (%s). %s\n",
				e.osv, e.osv, e.module, e.found, e.fix(), e.labelList(), text)
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // the job summary path the workflow passes
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
