package gitproto

import (
	"maps"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
)

func TestDecodeV2Peeled(t *testing.T) {
	t.Parallel()
	tag := strings.Repeat("a", 64)
	commit := strings.Repeat("b", 64)
	wire := pkt(tag+" refs/tags/converted/main peeled:"+commit+"\n") +
		pkt(commit+" refs/tags/converted/light\n") +
		pkt(tag+" refs/tags/v1 peeled:"+commit+"\n") +
		"0000"

	got, err := decodeV2Peeled(strings.NewReader(wire), "refs/tags/converted/")
	if err != nil {
		t.Fatalf("decodeV2Peeled: %v", err)
	}
	want := map[plumbing.ReferenceName]plumbing.Hash{"refs/tags/converted/main": plumbing.NewHash(commit)}
	if !maps.Equal(got, want) {
		t.Errorf("decodeV2Peeled = %v, want %v", got, want)
	}

	if _, err := decodeV2Peeled(strings.NewReader(pkt(tag+" refs/tags/converted/x peeled:zz\n")+"0000"), "refs/tags/"); err == nil {
		t.Error("decodeV2Peeled accepted a malformed peeled value")
	}
}

func TestPeeledFromAdv(t *testing.T) {
	t.Parallel()
	commit := plumbing.NewHash(strings.Repeat("b", 40))
	adv := &packp.AdvRefs{References: []*plumbing.Reference{
		plumbing.NewHashReference("refs/tags/converted/main", plumbing.NewHash(strings.Repeat("a", 40))),
		plumbing.NewHashReference("refs/tags/converted/main^{}", commit),
		plumbing.NewHashReference("refs/tags/v1^{}", commit),
	}}
	want := map[plumbing.ReferenceName]plumbing.Hash{"refs/tags/converted/main": commit}
	if got := peeledFromAdv(adv, "refs/tags/converted/"); !maps.Equal(got, want) {
		t.Errorf("peeledFromAdv = %v, want %v", got, want)
	}
}
