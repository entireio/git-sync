package validation

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
)

func TestNormalizeProtocolMode(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "default", input: "", want: ProtocolAuto},
		{name: "auto", input: ProtocolAuto, want: ProtocolAuto},
		{name: "v1", input: ProtocolV1, want: ProtocolV1},
		{name: "v2", input: ProtocolV2, want: ProtocolV2},
		{name: "invalid", input: "v3", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeProtocolMode(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeProtocolMode: %v", err)
			}
			if got != tt.want {
				t.Fatalf("NormalizeProtocolMode(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestParseMapping(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantSrc string
		wantDst string
		wantErr bool
	}{
		{name: "short refs", input: "main:stable", wantSrc: "main", wantDst: "stable"},
		{name: "trim whitespace", input: " refs/heads/main : refs/heads/stable ", wantSrc: "refs/heads/main", wantDst: "refs/heads/stable"},
		{name: "missing colon", input: "main", wantErr: true},
		{name: "empty source", input: ":stable", wantErr: true},
		{name: "empty target", input: "main:", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMapping(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMapping: %v", err)
			}
			if got.Source != tt.wantSrc || got.Target != tt.wantDst {
				t.Fatalf("ParseMapping(%q) = %+v, want source=%q target=%q", tt.input, got, tt.wantSrc, tt.wantDst)
			}
		})
	}
}

func TestValidateEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		source  string
		target  string
		wantErr bool
	}{
		{name: "different URLs", source: "https://src.example/r.git", target: "https://dst.example/r.git"},
		{name: "same URL", source: "https://example.com/r.git", target: "https://example.com/r.git", wantErr: true},
		{name: "same URL with surrounding whitespace", source: "  https://example.com/r.git", target: "https://example.com/r.git\t", wantErr: true},
		{name: "same URL with userinfo", source: "https://user@example.com/r.git", target: "https://example.com/r.git", wantErr: true},
		{name: "same URL with default https port", source: "https://example.com:443/r.git", target: "https://example.com/r.git", wantErr: true},
		{name: "same URL with default http port", source: "http://example.com:80/r.git", target: "http://example.com/r.git", wantErr: true},
		{name: "same URL with mixed host case", source: "https://EXAMPLE.com/r.git", target: "https://example.com/r.git", wantErr: true},
		{name: "different non-default port", source: "https://example.com:8443/r.git", target: "https://example.com/r.git"},
		{name: "empty source defers to other checks", source: "", target: "https://example.com/r.git"},
		{name: "empty target defers to other checks", source: "https://example.com/r.git", target: ""},
		{name: "both empty defers to other checks", source: "", target: ""},
		{name: "differ only by trailing slash", source: "https://example.com/r.git", target: "https://example.com/r.git/", wantErr: true},
		{name: "differ only by repeated trailing slashes", source: "https://example.com/r.git//", target: "https://example.com/r.git/", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateEndpoints(tt.source, tt.target)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ValidateEndpoints(%q, %q) = nil, want error", tt.source, tt.target)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateEndpoints(%q, %q) = %v, want nil", tt.source, tt.target, err)
			}
		})
	}
}

func TestValidateEndpointsDoesNotLeakCredentials(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t"
	urls := []string{
		"https://user:" + secret + "@example.com/r.git",
		"https://" + secret + "@example.com/r.git",
		"ssh://user:" + secret + "@example.com/r.git",
		"entire://user:" + secret + "@example.com/r.git",
		secret + "@example.com:r.git",
	}
	for _, u := range urls {
		t.Run(u, func(t *testing.T) {
			t.Parallel()

			err := ValidateEndpoints(u, u)
			if err == nil {
				t.Fatalf("ValidateEndpoints(%q, %q) = nil, want error", u, u)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks the credential: %v", err)
			}
		})
	}
}

func TestNormalizeMappingAllowOther(t *testing.T) {
	tests := []struct {
		name       string
		mapping    RefMapping
		allowOther bool
		wantErr    bool
	}{
		{name: "notes ref blocked by default", mapping: RefMapping{Source: "refs/notes/commits", Target: "refs/notes/commits"}, wantErr: true},
		{name: "notes ref allowed with allowOther", mapping: RefMapping{Source: "refs/notes/commits", Target: "refs/notes/commits"}, allowOther: true},
		{name: "pull ref allowed with allowOther", mapping: RefMapping{Source: "refs/pull/1/head", Target: "refs/pull/1/head"}, allowOther: true},
		{name: "cross-kind still blocked with allowOther", mapping: RefMapping{Source: "refs/heads/main", Target: "refs/notes/commits"}, allowOther: true, wantErr: true},
		{name: "branch unchanged when allowOther", mapping: RefMapping{Source: "refs/heads/main", Target: "refs/heads/main"}, allowOther: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NormalizeMapping(tt.mapping, tt.allowOther)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NormalizeMapping(%+v, %v) = nil, want error", tt.mapping, tt.allowOther)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeMapping(%+v, %v) = %v, want nil", tt.mapping, tt.allowOther, err)
			}
		})
	}
}

func TestParseHaveRef(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  plumbing.ReferenceName
	}{
		{name: "short branch", input: "main", want: plumbing.NewBranchReferenceName("main")},
		{name: "trim short branch", input: " main ", want: plumbing.NewBranchReferenceName("main")},
		{name: "fully qualified", input: "refs/tags/v1.0.0", want: plumbing.ReferenceName("refs/tags/v1.0.0")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseHaveRef(tt.input); got != tt.want {
				t.Fatalf("ParseHaveRef(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// A mapped ref reaches the same places an advertised one does, so a name git
// would reject must not get through — including via the short-name form, where
// the "refs/heads/" prefix is added for the caller.
func TestNormalizeMappingRejectsInvalidRefNames(t *testing.T) {
	cases := []struct {
		name string
		m    RefMapping
	}{
		{"traversal in target", RefMapping{Source: "refs/heads/main", Target: "refs/heads/../../config"}},
		{"traversal in source", RefMapping{Source: "refs/heads/../../config", Target: "refs/heads/main"}},
		{"NUL in target", RefMapping{Source: "refs/heads/main", Target: "refs/heads/x\x00report-status"}},
		{"newline in target", RefMapping{Source: "refs/heads/main", Target: "refs/heads/x\ny"}},
		{"traversal via short name", RefMapping{Source: "main", Target: "../../config"}},
		{"control char via short name", RefMapping{Source: "main", Target: "x\x1b[2K"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NormalizeMapping(tc.m, true); err == nil {
				t.Fatalf("NormalizeMapping(%q -> %q) = nil error, want rejection", tc.m.Source, tc.m.Target)
			}
		})
	}
}

func TestNormalizeMappingStillAcceptsLegitimateNames(t *testing.T) {
	cases := []RefMapping{
		{Source: "main", Target: "mirror-main"},
		{Source: "refs/heads/main", Target: "refs/heads/main"},
		{Source: "refs/tags/v1.0.0", Target: "refs/tags/v1.0.0"},
		{Source: "refs/heads/feature/nested-1.2", Target: "refs/heads/feature/nested-1.2"},
		{Source: "refs/notes/commits", Target: "refs/notes/commits"},
	}
	for _, m := range cases {
		if _, err := NormalizeMapping(m, true); err != nil {
			t.Errorf("NormalizeMapping(%q -> %q) = %v, want no error", m.Source, m.Target, err)
		}
	}
}

// An include prefix that no ref name can start with scopes a request to
// nothing, and nothing is a legal scope: the run plans zero refs and succeeds,
// so the typo never surfaces. Rejecting the shape is the only signal.
func TestValidateIncludeRefPrefixes(t *testing.T) {
	for _, ok := range [][]string{nil, {}, {"refs/"}, {"refs/heads/entire/native/"}, {" refs/tags/ "}} {
		if err := ValidateIncludeRefPrefixes(ok); err != nil {
			t.Errorf("ValidateIncludeRefPrefixes(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range [][]string{{""}, {"  "}, {"heads/entire/"}, {"refs/heads/", "entire/"}} {
		if err := ValidateIncludeRefPrefixes(bad); err == nil {
			t.Errorf("ValidateIncludeRefPrefixes(%q) = nil, want an error", bad)
		}
	}
}

// A bad independent-history prefix never fails a sync, it quietly keeps the
// full have list, so the shape is rejected up front.
func TestValidateIndependentHistoryRefPrefixes(t *testing.T) {
	for _, ok := range [][]string{nil, {}, {"refs/entire/checkpoints/"}, {"refs/notes/", "refs/entire/"}, {" refs/entire/ "}} {
		if err := ValidateIndependentHistoryRefPrefixes(ok); err != nil {
			t.Errorf("ValidateIndependentHistoryRefPrefixes(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range [][]string{{""}, {"  "}, {"entire/checkpoints/"}, {"refs/heads/", "heads/"}} {
		if err := ValidateIndependentHistoryRefPrefixes(bad); err == nil {
			t.Errorf("ValidateIndependentHistoryRefPrefixes(%q) = nil, want an error", bad)
		}
	}
}
