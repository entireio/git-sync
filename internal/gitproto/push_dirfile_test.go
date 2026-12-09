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

const dirFileConflictStatus = "ref name conflicts with an existing ref namespace"

// dirFileTarget is a receive-pack server that refuses a create whose name is a
// directory or file prefix of an existing ref. Like entiredb and stock git, it
// leaves refs deleted in the same request out of that check, so the conflict
// only shows when a delete and its colliding create land in different requests
// (ENT-4415).
type dirFileTarget struct {
	mu   sync.Mutex
	refs map[plumbing.ReferenceName]plumbing.Hash
}

func newDirFileTarget(refs ...plumbing.ReferenceName) *dirFileTarget {
	d := &dirFileTarget{refs: make(map[plumbing.ReferenceName]plumbing.Hash)}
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
