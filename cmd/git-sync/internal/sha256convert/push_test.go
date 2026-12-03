package sha256convert

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
)

func TestPlanPush(t *testing.T) {
	t.Parallel()

	a := plumbing.NewHash(strings.Repeat("a", 64))
	b := plumbing.NewHash(strings.Repeat("b", 64))
	local := map[plumbing.ReferenceName]plumbing.Hash{
		"refs/heads/feature":     a,
		"refs/heads/main":        b,
		"refs/notes/sha1-origin": a,
		"refs/tags/v1":           b,
	}

	tests := []struct {
		name    string
		remote  map[plumbing.ReferenceName]plumbing.Hash
		head    plumbing.ReferenceName
		want    []plumbing.ReferenceName
		wantErr string
	}{
		{
			name: "empty target, head first",
			head: "refs/heads/main",
			want: []plumbing.ReferenceName{"refs/heads/main", "refs/heads/feature", "refs/notes/sha1-origin", "refs/tags/v1"},
		},
		{
			name: "no head",
			want: []plumbing.ReferenceName{"refs/heads/feature", "refs/heads/main", "refs/notes/sha1-origin", "refs/tags/v1"},
		},
		{
			name:   "refs already pushed are skipped",
			remote: map[plumbing.ReferenceName]plumbing.Hash{"refs/heads/main": b, "refs/tags/v1": b, "refs/gittuf/policy": a},
			head:   "refs/heads/main",
			want:   []plumbing.ReferenceName{"refs/heads/feature", "refs/notes/sha1-origin"},
		},
		{
			name:   "nothing left to push",
			remote: local,
			head:   "refs/heads/main",
			want:   []plumbing.ReferenceName{},
		},
		{
			name:    "ref at another object",
			remote:  map[plumbing.ReferenceName]plumbing.Hash{"refs/heads/main": a, "refs/tags/v1": a},
			head:    "refs/heads/main",
			wantErr: "target already has refs/heads/main (" + a.String() + "), refs/tags/v1 (" + a.String() + ")",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			commands, err := planPush(local, tt.remote, tt.head)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("planPush error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("planPush: %v", err)
			}
			got := make([]plumbing.ReferenceName, 0, len(commands))
			for _, c := range commands {
				if !c.Old.IsZero() || c.Delete || c.New != local[c.Name] {
					t.Errorf("command %+v must create %s at %s", c, c.Name, local[c.Name])
				}
				got = append(got, c.Name)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("planPush order = %v, want %v", got, tt.want)
			}
		})
	}
}
