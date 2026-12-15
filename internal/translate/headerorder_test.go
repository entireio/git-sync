package translate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestConvertCommit_HeaderOrder(t *testing.T) {
	t.Parallel()

	oid := strings.Repeat("ab", 20)
	const author = "author A <a@example.com> 0 +0000\n"
	const committer = "committer A <a@example.com> 0 +0000\n"
	tests := []struct {
		name    string
		header  string
		wantErr string
	}{
		{name: "tree then parents", header: "tree " + oid + "\nparent " + oid + "\nparent " + oid + "\n" + author + committer},
		{name: "no tree", header: author + committer, wantErr: "first header must be tree"},
		{name: "tree after author", header: author + "tree " + oid + "\n" + committer, wantErr: "first header must be tree"},
		{name: "parent before tree", header: "parent " + oid + "\ntree " + oid + "\n" + author + committer, wantErr: "first header must be tree"},
		{name: "two trees", header: "tree " + oid + "\ntree " + oid + "\n" + author + committer, wantErr: "more than one tree"},
		{name: "tree after parent", header: "tree " + oid + "\nparent " + oid + "\ntree " + oid + "\n" + author + committer, wantErr: "more than one tree"},
		{name: "parent after author", header: "tree " + oid + "\n" + author + "parent " + oid + "\n" + committer, wantErr: "parent after"},
		{name: "parent after copied header", header: "tree " + oid + "\nchange-id zzzz\nparent " + oid + "\n" + author + committer, wantErr: "parent after"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			raw := tt.header + "\nmsg\n"
			got, err := ConvertCommit([]byte(raw), formatcfg.SHA1, formatcfg.SHA256, Headers{},
				func(h plumbing.Hash, _ bool) (plumbing.Hash, error) { return h, nil })
			if tt.wantErr == "" {
				if err != nil || string(got) != raw {
					t.Fatalf("got %q, %v, want the input unchanged", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestTranslate_GitlinkModeIgnoresPermissionBits(t *testing.T) {
	t.Parallel()

	src := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256))
	sub := plumbing.NewHash(fmt.Sprintf("%064d", 7))
	subSHA1 := plumbing.NewHash(fmt.Sprintf("%040d", 7))
	want := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA1))
	for _, mode := range []string{"160644", "167777"} {
		tree := writeTreeEntries(t, src, []treeEntry{{mode, "vendor", sub}})

		_, err := New(src, memory.NewStorage(), formatcfg.SHA256, formatcfg.SHA1, nil).Translate(tree)
		if !errors.Is(err, ErrGitlink) {
			t.Fatalf("mode %s without a seed: got %v, want ErrGitlink", mode, err)
		}

		tr := New(src, memory.NewStorage(), formatcfg.SHA256, formatcfg.SHA1, map[plumbing.Hash]plumbing.Hash{sub: subSHA1})
		got, err := tr.Translate(tree)
		if err != nil {
			t.Fatalf("mode %s with a seed: %v", mode, err)
		}
		if wantTree := writeTreeEntries(t, want, []treeEntry{{mode, "vendor", subSHA1}}); got != wantTree {
			t.Fatalf("mode %s: got %s, want %s", mode, got, wantTree)
		}
		if used, want := tr.SeedsUsed(), []Pair{{Source: sub, Target: subSHA1}}; !slices.Equal(used, want) {
			t.Errorf("mode %s: seeds used %v, want %v", mode, used, want)
		}
	}
}
