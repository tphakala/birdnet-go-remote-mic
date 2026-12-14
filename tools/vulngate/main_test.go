package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Excerpts of real govulncheck v1.11.0 JSON output: lines copied from scans of
// cmd/remotemic built with go1.27.1, with traces cut to their first frame and
// the SBOM and OSV records trimmed to the fields vulngate reads.
const (
	srcConfig = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scanner_version":"v1.11.0","db":"https://vuln.go.dev","db_last_modified":"2026-12-11T21:51:05Z","go_version":"go1.27.1","scan_level":"symbol","scan_mode":"source"}}`
	binConfig = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scanner_version":"v1.11.0","db":"https://vuln.go.dev","db_last_modified":"2026-12-11T21:51:05Z","scan_level":"symbol","scan_mode":"binary"}}`
	sbom      = `{"SBOM":{"go_version":"go1.27.1"}}`

	// A: GO-2026-6612, called, fixed in v1.27.2, at module, package and two
	// symbol levels.
	osvA        = `{"osv":{"id":"GO-2026-6612","summary":"Double flow control refund on HTTP/2 server streams in net/http"}}`
	findAModule = `{"finding":{"osv":"GO-2026-6612","fixed_version":"v1.27.2","trace":[{"module":"stdlib","version":"v1.27.1"}]}}`
	findAPkg    = `{"finding":{"osv":"GO-2026-6612","fixed_version":"v1.27.2","trace":[{"module":"stdlib","version":"v1.27.1","package":"net/http/internal/http2"}]}}`
	findASym1   = `{"finding":{"osv":"GO-2026-6612","fixed_version":"v1.27.2","trace":[{"module":"stdlib","version":"v1.27.1","package":"net/http/internal/http2","function":"ServeConn","receiver":"*Server"}]}}`
	findASym2   = `{"finding":{"osv":"GO-2026-6612","fixed_version":"v1.27.2","trace":[{"module":"stdlib","version":"v1.27.1","package":"net/http/internal/http2","function":"Close"}]}}`

	// B: GO-2026-6609 at symbol level with fixed_version dropped, which is
	// how govulncheck reports a vulnerability that has no fix yet.
	osvB    = `{"osv":{"id":"GO-2026-6609","summary":"Lack of limit on size of parsed Range headers in net/http"}}`
	findB   = `{"finding":{"osv":"GO-2026-6609","trace":[{"module":"stdlib","version":"v1.27.1","package":"net/http","function":"ServeContent"}]}}`
	idA     = "GO-2026-6612"
	idB     = "GO-2026-6609"
	idXNet  = "GO-2026-5026"
	osvXNet = `{"osv":{"id":"GO-2026-5026","summary":"Invoking failure to reject ASCII-only Punycode-encoded labels in golang.org/x/net/idna"}}`
	// A module-level finding from a binary scan of the stripped v0.4.0 release.
	findXNet = `{"finding":{"osv":"GO-2026-5026","fixed_version":"v0.57.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0"}]}}`
)

const amd64File = "linux-amd64.json"

func lines(ls ...string) string { return strings.Join(ls, "\n") + "\n" }

func TestRun(t *testing.T) {
	t.Parallel()
	calledA := []string{osvA, findAModule, findAPkg, findASym1, findASym2}
	type file struct{ name, body string }
	for _, tc := range []struct {
		name  string
		files []file // passed in this order
		// Each ::error:: or ::warning:: line as "error|warning <OSV id> (<labels>)",
		// in output order; the summary must list the same entries, the errors
		// under the blocking heading and the warnings under the no-fix one.
		wantAnnotations []string
		wantErr         error
	}{
		{
			name: "a called finding with a fix blocks across inputs, warnings still print",
			files: []file{
				{"linux-arm64.json", lines(slices.Concat([]string{srcConfig, sbom}, calledA, []string{osvB, findB})...)},
				{amd64File, lines(slices.Concat([]string{srcConfig, sbom}, calledA)...)},
			},
			wantAnnotations: []string{
				"warning " + idB + " (linux-arm64)",
				"error " + idA + " (linux-amd64, linux-arm64)",
			},
			wantErr: ErrFixAvailable,
		},
		{
			name:            "a called finding without a fix only warns",
			files:           []file{{amd64File, lines(srcConfig, sbom, osvB, findB)}},
			wantAnnotations: []string{"warning " + idB + " (linux-amd64)"},
		},
		{
			name:  "source: imported or required but not called passes",
			files: []file{{amd64File, lines(srcConfig, sbom, osvA, findAModule, findAPkg)}},
		},
		{
			name:            "binary: a module-level finding with a fix blocks",
			files:           []file{{"linux-arm64.json", lines(binConfig, sbom, osvXNet, findXNet)}},
			wantAnnotations: []string{"error " + idXNet + " (linux-arm64)"},
			wantErr:         ErrFixAvailable,
		},
		// Unusable scan output fails closed, even next to a blocking finding.
		{
			name:    "empty output fails",
			files:   []file{{amd64File, ""}},
			wantErr: ErrIncompleteScan,
		},
		{
			name:    "output of a scan that failed after config fails",
			files:   []file{{amd64File, lines(binConfig)}},
			wantErr: ErrIncompleteScan,
		},
		{
			name:    "module scan level fails",
			files:   []file{{amd64File, lines(slices.Concat([]string{strings.Replace(srcConfig, `"symbol"`, `"module"`, 1), sbom}, calledA)...)}},
			wantErr: ErrUnsupportedScan,
		},
		{
			name:    "extract scan mode fails",
			files:   []file{{amd64File, lines(slices.Concat([]string{strings.Replace(srcConfig, `"source"`, `"extract"`, 1), sbom}, calledA)...)}},
			wantErr: ErrUnsupportedScan,
		},
		{
			name:    "no parseable Go version fails",
			files:   []file{{amd64File, lines(slices.Concat([]string{srcConfig, `{"SBOM":{"go_version":"go"}}`}, calledA)...)}},
			wantErr: ErrUnsupportedScan,
		},
		{
			name: "a finding without a trace fails",
			files: []file{{amd64File, lines(slices.Concat([]string{srcConfig, sbom}, calledA,
				[]string{`{"finding":{"osv":"GO-2026-6612","fixed_version":"v1.27.2","trace":[]}}`})...)}},
			wantErr: ErrBadFinding,
		},
		{
			name: "a finding without an OSV id fails",
			files: []file{{amd64File, lines(slices.Concat([]string{srcConfig, sbom}, calledA,
				[]string{`{"finding":{"osv":"","fixed_version":"v1.27.2","trace":[{"module":"stdlib","version":"v1.27.1","package":"net/http/internal/http2","function":"Close"}]}}`})...)}},
			wantErr: ErrBadFinding,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			summary := filepath.Join(dir, "summary.md")
			args := []string{"-summary", summary}
			for _, f := range tc.files {
				p := filepath.Join(dir, f.name)
				if err := os.WriteFile(p, []byte(f.body), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, p)
			}
			var out bytes.Buffer
			err := run(args, &out)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("run: got %v, want nil", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("run: got %v, want %v", err, tc.wantErr)
			}
			if got := annotations(out.String()); !slices.Equal(got, tc.wantAnnotations) {
				t.Errorf("annotations %q, want %q; output:\n%s", got, tc.wantAnnotations, out.String())
			}

			raw, readErr := os.ReadFile(summary) //nolint:gosec // a path in the test's temp dir
			if tc.wantErr != nil && !errors.Is(tc.wantErr, ErrFixAvailable) {
				if readErr == nil {
					t.Errorf("summary written for unusable input:\n%s", raw)
				}
				return
			}
			if readErr != nil {
				t.Fatal(readErr)
			}
			// The summary groups blocking entries before warnings, so compare
			// regardless of order.
			if got, want := slices.Sorted(slices.Values(summaryEntries(string(raw)))), slices.Sorted(slices.Values(tc.wantAnnotations)); !slices.Equal(got, want) {
				t.Errorf("summary entries %q, want %q; summary:\n%s", got, want, raw)
			}
			if clean := strings.Contains(string(raw), "No known vulnerability"); clean != (len(tc.wantAnnotations) == 0) {
				t.Errorf("summary says no known vulnerability: %v, want %v; summary:\n%s", clean, len(tc.wantAnnotations) == 0, raw)
			}
		})
	}
}

// annotationRE matches a workflow annotation: kind, OSV id, and the labels in
// the trailing parentheses.
var annotationRE = regexp.MustCompile(`^::(error|warning)::(\S+) .*\(([^)]*)\)$`)

// annotations returns the ::error:: and ::warning:: lines of out as
// "kind id (labels)", in output order.
func annotations(out string) []string {
	var got []string
	for l := range strings.Lines(out) {
		if m := annotationRE.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
			got = append(got, m[1]+" "+m[2]+" ("+m[3]+")")
		}
	}
	return got
}

// summaryItemRE matches a summary entry: OSV id, then the labels in the first
// parentheses after the versions.
var summaryItemRE = regexp.MustCompile(`^- \[(\S+)\]\([^)]*\): [^(]*\(([^)]*)\)\.`)

// summaryEntries returns the summary's entries as "kind id (labels)", where
// kind is "error" under the blocking heading and "warning" under the no-fix one.
func summaryEntries(summary string) []string {
	var got []string
	kind := "outside a section"
	for l := range strings.Lines(summary) {
		switch {
		case strings.HasPrefix(l, "### ") && strings.Contains(l, "(blocking)"):
			kind = "error"
		case strings.HasPrefix(l, "### ") && strings.Contains(l, "(warning)"):
			kind = "warning"
		}
		if m := summaryItemRE.FindStringSubmatch(l); m != nil {
			got = append(got, kind+" "+m[1]+" ("+m[2]+")")
		}
	}
	return got
}
