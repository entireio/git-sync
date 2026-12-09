package gitproto

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/stretchr/testify/require"
)

const (
	dirFileConflictStatus = "ref name conflicts with an existing ref namespace"
	protectedDeleteStatus = "deletion of the current branch prohibited"
)

// dirFileTarget is a receive-pack server that refuses a create whose name is a
// directory or file prefix of an existing ref. Like entiredb and stock git, it
// leaves refs deleted in the same request out of that check, so the conflict
// only shows when a delete and its colliding create land in different requests
// (ENT-4415).
//
// Deletes of refs in protected are refused, as a target does for its current
// branch. With failDeletes set, any request carrying a delete fails outright.
type dirFileTarget struct {
	mu          sync.Mutex
	refs        map[plumbing.ReferenceName]plumbing.Hash
	protected   map[plumbing.ReferenceName]bool
	failDeletes bool
}

func newDirFileTarget(refs ...plumbing.ReferenceName) *dirFileTarget {
	d := &dirFileTarget{
		refs:      make(map[plumbing.ReferenceName]plumbing.Hash),
		protected: make(map[plumbing.ReferenceName]bool),
	}
	for _, r := range refs {
		d.refs[r] = plumbing.NewHash("1111111111111111111111111111111111111111")
	}
	return d
}

func (d *dirFileTarget) conflicts(name plumbing.ReferenceName, deleting map[plumbing.ReferenceName]bool) bool {
	for existing := range d.refs {
		if deleting[existing] {
			continue
		}
		if strings.HasPrefix(existing.String(), name.String()+"/") ||
			strings.HasPrefix(name.String(), existing.String()+"/") {
			return true
		}
	}
	return false
}

func (d *dirFileTarget) apply(req *packp.UpdateRequests) *packp.ReportStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	deleting := make(map[plumbing.ReferenceName]bool)
	for _, cmd := range req.Commands {
		if cmd.New.IsZero() {
			deleting[cmd.Name] = true
		}
	}
	report := &packp.ReportStatus{UnpackStatus: "ok"}
	for _, cmd := range req.Commands {
		status := "ok"
		switch {
		case cmd.New.IsZero() && d.protected[cmd.Name]:
			status = protectedDeleteStatus
		case cmd.New.IsZero():
			delete(d.refs, cmd.Name)
		case d.conflicts(cmd.Name, deleting):
			status = dirFileConflictStatus
		default:
			d.refs[cmd.Name] = cmd.New
		}
		report.CommandStatuses = append(report.CommandStatuses, &packp.CommandStatus{
			ReferenceName: cmd.Name,
			Status:        status,
		})
	}
	return report
}

func (d *dirFileTarget) names() []plumbing.ReferenceName {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.refs))
}

func (d *dirFileTarget) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		_ = r.Body.Close()
		req := &packp.UpdateRequests{}
		if err := req.Decode(bytes.NewReader(body)); err != nil {
			t.Errorf("decode update requests: %v", err)
		}
		if d.failDeletes && slices.ContainsFunc(req.Commands, func(c *packp.Command) bool { return c.New.IsZero() }) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		report := d.apply(req)
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		w.WriteHeader(http.StatusOK)
		if err := report.Encode(w); err != nil {
			t.Errorf("encode report: %v", err)
		}
	}))
}

func TestPushDeletesBeforeCollidingCreates(t *testing.T) {
	t.Parallel()

	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")

	push := map[string]func(*Pusher, []PushCommand) error{
		"PushCommands": func(p *Pusher, cmds []PushCommand) error {
			return p.PushCommands(t.Context(), cmds)
		},
		"PushObjects": func(p *Pusher, cmds []PushCommand) error {
			return p.PushObjects(t.Context(), cmds, memory.NewStorage(), nil)
		},
	}

	tests := []struct {
		name     string
		existing plumbing.ReferenceName
		create   plumbing.ReferenceName
	}{
		{
			name:     "create X while deleting X/...",
			existing: "refs/heads/x/y",
			create:   "refs/heads/x",
		},
		{
			name:     "create X/... while deleting X",
			existing: "refs/heads/x",
			create:   "refs/heads/x/y",
		},
	}

	for method, pushFn := range push {
		for _, maxRefUpdates := range []int{0, 1} {
			for _, tt := range tests {
				t.Run(fmt.Sprintf("%s/%s/max=%d", method, tt.name, maxRefUpdates), func(t *testing.T) {
					t.Parallel()

					target := newDirFileTarget(tt.existing, "refs/heads/main")
					srv := target.server(t)
					defer srv.Close()

					adv := &packp.AdvRefs{}
					adv.Capabilities.Set(capability.ReportStatus)
					adv.Capabilities.Set(capability.DeleteRefs)
					pusher := NewPusher(connForServer(t, srv), adv, false)
					pusher.MaxRefUpdates = maxRefUpdates

					// The planner sorts by target ref name, so the commands
					// reach the pusher in that order.
					cmds := []PushCommand{
						{Name: tt.create, New: newHash},
						{Name: tt.existing, Old: oldHash, Delete: true},
					}
					slices.SortFunc(cmds, func(a, b PushCommand) int {
						return strings.Compare(a.Name.String(), b.Name.String())
					})

					require.NoError(t, pushFn(pusher, cmds))
					require.Equal(t, []plumbing.ReferenceName{"refs/heads/main", tt.create}, target.names())
				})
			}
		}
	}
}

func TestPushContinuesPastRefusedDeletes(t *testing.T) {
	t.Parallel()

	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")

	push := map[string]func(*Pusher, []PushCommand) error{
		"PushCommands": func(p *Pusher, cmds []PushCommand) error {
			return p.PushCommands(t.Context(), cmds)
		},
		"PushObjects": func(p *Pusher, cmds []PushCommand) error {
			return p.PushObjects(t.Context(), cmds, memory.NewStorage(), nil)
		},
	}

	for method, pushFn := range push {
		for _, maxRefUpdates := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("%s/max=%d", method, maxRefUpdates), func(t *testing.T) {
				t.Parallel()

				target := newDirFileTarget("refs/heads/main", "refs/heads/x/y")
				target.protected["refs/heads/main"] = true
				srv := target.server(t)
				defer srv.Close()

				adv := &packp.AdvRefs{}
				adv.Capabilities.Set(capability.ReportStatus)
				adv.Capabilities.Set(capability.DeleteRefs)
				pusher := NewPusher(connForServer(t, srv), adv, false)
				pusher.MaxRefUpdates = maxRefUpdates

				// The refused delete of main sorts ahead of the delete of x/y
				// that the create of x depends on.
				err := pushFn(pusher, []PushCommand{
					{Name: "refs/heads/main", Old: oldHash, Delete: true},
					{Name: "refs/heads/trunk", New: newHash},
					{Name: "refs/heads/x", New: newHash},
					{Name: "refs/heads/x/y", Old: oldHash, Delete: true},
				})

				require.Error(t, err)
				require.True(t, IsRefRejection(err), "err = %v", err)
				var rejected *RefRejectedError
				require.ErrorAs(t, err, &rejected)
				require.Equal(t, "refs/heads/main", rejected.Ref)
				require.Contains(t, rejected.Reason, protectedDeleteStatus)
				require.Equal(t, []plumbing.ReferenceName{"refs/heads/main", "refs/heads/trunk", "refs/heads/x"}, target.names())
			})
		}
	}
}

func TestPushStopsWhenDeletesFail(t *testing.T) {
	t.Parallel()

	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")

	push := map[string]func(*Pusher, []PushCommand) error{
		"PushCommands": func(p *Pusher, cmds []PushCommand) error {
			return p.PushCommands(t.Context(), cmds)
		},
		"PushObjects": func(p *Pusher, cmds []PushCommand) error {
			return p.PushObjects(t.Context(), cmds, memory.NewStorage(), nil)
		},
	}

	for method, pushFn := range push {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			target := newDirFileTarget("refs/heads/old")
			target.failDeletes = true
			srv := target.server(t)
			defer srv.Close()

			adv := &packp.AdvRefs{}
			adv.Capabilities.Set(capability.ReportStatus)
			adv.Capabilities.Set(capability.DeleteRefs)
			pusher := NewPusher(connForServer(t, srv), adv, false)
			pusher.MaxRefUpdates = 1

			err := pushFn(pusher, []PushCommand{
				{Name: "refs/heads/new", New: newHash},
				{Name: "refs/heads/old", Old: oldHash, Delete: true},
			})

			require.Error(t, err)
			require.False(t, IsRefRejection(err), "err = %v", err)
			require.Equal(t, []plumbing.ReferenceName{"refs/heads/old"}, target.names())
		})
	}
}

func TestPushLogsOnlyBatchesThatLanded(t *testing.T) {
	t.Parallel()

	newHash := plumbing.NewHash("2222222222222222222222222222222222222222")
	oldHash := plumbing.NewHash("1111111111111111111111111111111111111111")

	push := map[string]func(*Pusher, []PushCommand) error{
		"PushCommands": func(p *Pusher, cmds []PushCommand) error {
			return p.PushCommands(t.Context(), cmds)
		},
		"PushObjects": func(p *Pusher, cmds []PushCommand) error {
			return p.PushObjects(t.Context(), cmds, memory.NewStorage(), nil)
		},
	}

	for method, pushFn := range push {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			target := newDirFileTarget("refs/heads/main", "refs/heads/x/y")
			target.protected["refs/heads/main"] = true
			srv := target.server(t)
			defer srv.Close()

			adv := &packp.AdvRefs{}
			adv.Capabilities.Set(capability.ReportStatus)
			adv.Capabilities.Set(capability.DeleteRefs)
			var out bytes.Buffer
			conn := connForServer(t, srv)
			conn.ProgressOut = &out
			pusher := NewPusher(conn, adv, true)
			pusher.MaxRefUpdates = 1

			err := pushFn(pusher, []PushCommand{
				{Name: "refs/heads/main", Old: oldHash, Delete: true},
				{Name: "refs/heads/trunk", New: newHash},
				{Name: "refs/heads/x", New: newHash},
				{Name: "refs/heads/x/y", Old: oldHash, Delete: true},
			})

			require.True(t, IsRefRejection(err), "err = %v", err)
			require.NotContains(t, out.String(), "pushed ref-update batch 1/4")
			require.Contains(t, out.String(), "pushed ref-update batch 2/4 (1 refs)")
			require.Contains(t, out.String(), "pushed ref-update batch 3/4 (1 refs)")
			require.Contains(t, out.String(), "pushed ref-update batch 4/4 (1 refs)")
		})
	}
}
