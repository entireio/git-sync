package main

import (
	"strings"
	"testing"

	"entire.io/entire/git-sync/cmd/git-sync/internal/sha256convert"
)

func TestResolveConvertSHA256Args(t *testing.T) {
	const url = "http://example.invalid/repo.git"
	const dir = "/tmp/out"
	const target = "https://example.invalid/new.git"

	tests := []struct {
		name    string
		req     sha256convert.Request
		args    []string
		wantURL string
		wantDir string
		wantTgt string
		wantErr string
	}{
		{
			name:    "both positionals",
			args:    []string{url, dir},
			wantURL: url,
			wantDir: dir,
		},
		{
			name:    "url flag plus positional dir — the reported bug",
			req:     sha256convert.Request{SourceURL: url},
			args:    []string{dir},
			wantURL: url,
			wantDir: dir,
		},
		{
			name:    "dir flag plus positional url",
			req:     sha256convert.Request{TargetDir: dir},
			args:    []string{url},
			wantURL: url,
			wantDir: dir,
		},
		{
			name:    "both flags, no positionals",
			req:     sha256convert.Request{SourceURL: url, TargetDir: dir},
			args:    nil,
			wantURL: url,
			wantDir: dir,
		},
		{
			name:    "positional target URL",
			args:    []string{url, target},
			wantURL: url,
			wantTgt: target,
		},
		{
			name:    "positional SCP-style target is a URL",
			args:    []string{url, "git@example.invalid:org/new.git"},
			wantURL: url,
			wantTgt: "git@example.invalid:org/new.git",
		},
		{
			name:    "relative dir with a colon after a slash",
			args:    []string{url, "./out:1"},
			wantURL: url,
			wantDir: "./out:1",
		},
		{
			name:    "dir flag plus positional target URL",
			req:     sha256convert.Request{TargetDir: dir},
			args:    []string{url, target},
			wantURL: url,
			wantDir: dir,
			wantTgt: target,
		},
		{
			name:    "target URL flag alone",
			req:     sha256convert.Request{TargetURL: target},
			args:    []string{url},
			wantURL: url,
			wantTgt: target,
		},
		{
			name:    "positional dir with dir flag",
			req:     sha256convert.Request{TargetDir: dir},
			args:    []string{url, "/tmp/other"},
			wantErr: "target is already set",
		},
		{
			name:    "positional URL with target URL flag",
			req:     sha256convert.Request{TargetURL: target},
			args:    []string{url, target},
			wantErr: "target is already set",
		},
		{
			name:    "missing dir",
			req:     sha256convert.Request{SourceURL: url},
			args:    nil,
			wantErr: "requires a source URL and a target directory",
		},
		{
			name:    "missing both",
			args:    nil,
			wantErr: "requires a source URL and a target directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req
			err := resolveConvertSHA256Args(&req, tt.args)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
			if tt.wantErr != "" {
				return
			}
			if req.SourceURL != tt.wantURL {
				t.Errorf("SourceURL: got %q, want %q", req.SourceURL, tt.wantURL)
			}
			if req.TargetDir != tt.wantDir {
				t.Errorf("TargetDir: got %q, want %q", req.TargetDir, tt.wantDir)
			}
			if req.TargetURL != tt.wantTgt {
				t.Errorf("TargetURL: got %q, want %q", req.TargetURL, tt.wantTgt)
			}
		})
	}
}
