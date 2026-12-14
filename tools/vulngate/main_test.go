package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
		name         string
		files        []file // passed in this order
		wantErr      error
		wantErrors   []string // OSV ids of the ::error:: lines, in order
		wantWarnings []string
		wantLabels   string // labels the ::error:: line names
		wantSummary  []string
	}{
		{
			name: "a called finding with a fix blocks across inputs, warnings still print",
			files: []file{
				{"linux-arm64.json", lines(slices.Concat([]string{srcConfig, sbom}, calledA, []string{osvB, findB})...)},
				{amd64File, lines(slices.Concat([]string{srcConfig, sbom}, calledA)...)},
			},
			wantErr:      ErrFixAvailable,
			wantErrors:   []string{idA},
			wantWarnings: []string{idB},
			wantLabels:   "linux-amd64, linux-arm64",
			wantSummary:  []string{idA, idB},
		},
		{
			name:         "a called finding without a fix only warns",
			files:        []file{{amd64File, lines(srcConfig, sbom, osvB, findB)}},
			wantWarnings: []string{idB},
			wantSummary:  []string{idB},
		},
		{
			name:  "source: imported or required but not called passes",
			files: []file{{amd64File, lines(srcConfig, sbom, osvA, findAModule, findAPkg)}},
		},
		{
			name:        "binary: a module-level finding with a fix blocks",
			files:       []file{{"linux-arm64.json", lines(binConfig, sbom, osvXNet, findXNet)}},
			wantErr:     ErrFixAvailable,
			wantErrors:  []string{idXNet},
			wantLabels:  "linux-arm64",
			wantSummary: []string{idXNet},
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

			checkAnnotations(t, out.String(), tc.wantErrors, tc.wantWarnings, tc.wantLabels)
			if len(tc.wantSummary) > 0 {
				raw, err := os.ReadFile(summary) //nolint:gosec // a path in the test's temp dir
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range tc.wantSummary {
					if !strings.Contains(string(raw), id) {
						t.Errorf("summary does not mention %s:\n%s", id, raw)
					}
				}
			}
		})
	}
}

// checkAnnotations checks the OSV ids of the ::error:: and ::warning:: lines in
// out, that every error line names wantLabels, and that the lines come in OSV
// id order (so a warning for a lower id precedes an error for a higher one).
func checkAnnotations(t *testing.T, out string, wantErrors, wantWarnings []string, wantLabels string) {
	t.Helper()
	var errs, warns, ids []string
	for l := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(l, "::error::"); ok {
			id := strings.Fields(rest)[0]
			errs, ids = append(errs, id), append(ids, id)
			if !strings.Contains(rest, "("+wantLabels+")") {
				t.Errorf("error line %q does not name labels (%s)", l, wantLabels)
			}
		} else if rest, ok := strings.CutPrefix(l, "::warning::"); ok {
			id := strings.Fields(rest)[0]
			warns, ids = append(warns, id), append(ids, id)
		}
	}
	if !slices.Equal(errs, wantErrors) {
		t.Errorf("error annotations for %v, want %v; output:\n%s", errs, wantErrors, out)
	}
	if !slices.Equal(warns, wantWarnings) {
		t.Errorf("warning annotations for %v, want %v; output:\n%s", warns, wantWarnings, out)
	}
	if !slices.IsSorted(ids) {
		t.Errorf("annotations not in OSV id order:\n%s", out)
	}
}
