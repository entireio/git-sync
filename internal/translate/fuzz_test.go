package translate

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
)

var fuzzHeaders = Headers{Copy: []string{"x-meta"}, Translate: []string{"x-base"}}

// fakeMap maps object IDs between formats by hashing them, which is
// injective in practice. It remembers each mapping so the conversion back
// can invert it.
type fakeMap struct {
	to      formatcfg.ObjectFormat
	inverse map[plumbing.Hash]plumbing.Hash
}

func newFakeMap(to formatcfg.ObjectFormat) *fakeMap {
	return &fakeMap{to: to, inverse: make(map[plumbing.Hash]plumbing.Hash)}
}

func (m *fakeMap) forward(oid plumbing.Hash, _ bool) (plumbing.Hash, error) {
	var sum []byte
	if m.to == formatcfg.SHA256 {
		s := sha256.Sum256(oid.Bytes())
		sum = s[:]
	} else {
		s := sha1.Sum(oid.Bytes())
		sum = s[:]
	}
	mapped, _ := plumbing.FromBytes(sum)
	m.inverse[mapped] = oid
	return mapped, nil
}

func (m *fakeMap) back(oid plumbing.Hash, _ bool) (plumbing.Hash, error) {
	if out, ok := m.inverse[oid]; ok {
		return out, nil
	}
	return plumbing.ZeroHash, errors.New("object ID the forward conversion did not produce")
}

func formats(sha256Source bool) (from, to formatcfg.ObjectFormat) {
	if sha256Source {
		return formatcfg.SHA256, formatcfg.SHA1
	}
	return formatcfg.SHA1, formatcfg.SHA256
}

// checkRoundTrip converts raw and converts the result back. When the first
// conversion succeeds, the second must succeed and give raw back, since
// the two hashes must name one object.
func checkRoundTrip(t *testing.T, typ plumbing.ObjectType, raw []byte, sha256Source bool) {
	t.Helper()
	from, to := formats(sha256Source)
	if knownLossy(typ, raw, to) {
		return
	}
	m := newFakeMap(to)
	there, err := ConvertObject(typ, raw, from, to, fuzzHeaders, m.forward)
	if err != nil {
		return
	}
	back, err := ConvertObject(typ, there, to, from, fuzzHeaders, m.back)
	if err != nil {
		t.Fatalf("%s %s to %s converted to\n%q\nwhich does not convert back: %v\ninput:\n%q", typ, from, to, there, err, raw)
	}
	if !bytes.Equal(back, raw) {
		t.Fatalf("%s %s to %s does not round-trip:\ninput: %q\nthere: %q\nback:  %q", typ, from, to, raw, there, back)
	}
}

// knownLossy reports inputs that convert but do not convert back. Git
// 2.56 converts each of them to the same bytes, so the loss is in the
// conversion git defines and not a converter bug. An
// object ID written in uppercase hex comes back in lowercase (gap G5). A
// commit is also lossy when a tag in one of its mergetag headers is.
func knownLossy(typ plumbing.ObjectType, raw []byte, to formatcfg.ObjectFormat) bool {
	header := raw
	if eoh := bytes.Index(raw, []byte("\n\n")); eoh >= 0 {
		header = raw[:eoh+1]
	}
	for line := range bytes.Lines(header) {
		line = bytes.TrimPrefix(line, []byte("mergetag "))
		line = bytes.TrimLeft(line, " ")
		for _, key := range []string{"tree ", "parent ", "object ", "x-base "} {
			if bytes.HasPrefix(line, []byte(key)) && bytes.ContainsAny(line[len(key):], "ABCDEF") {
				return true
			}
		}
	}
	switch typ {
	case plumbing.TagObject:
		return lossyTag(raw, to)
	case plumbing.CommitObject:
		var tag []byte
		for line := range bytes.Lines(header) {
			switch {
			case bytes.HasPrefix(line, []byte("mergetag ")):
				if tag != nil && lossyTag(tag, to) {
					return true
				}
				tag = append([]byte(nil), line[len("mergetag "):]...)
			case tag != nil && line[0] == ' ':
				tag = append(tag, line[1:]...)
			case tag != nil:
				if lossyTag(tag, to) {
					return true
				}
				tag = nil
			}
		}
		return tag != nil && lossyTag(tag, to)
	case plumbing.TreeObject, plumbing.BlobObject, plumbing.InvalidObject,
		plumbing.OFSDeltaObject, plumbing.REFDeltaObject, plumbing.AnyObject:
	}
	return false
}

// lossyTag reports a tag whose signatures do not survive the move between
// the tag body and its header. A NUL in a signed tag hides them, since git
// handles them as C strings. A gpgsig header other than one over format to
// is dropped. The signature header over format to must be the only one and
// the last header, and its value must hold one signature marker line, at
// its start.
// Otherwise it is not found again once it moves into the body. A signed
// tag must also have a blank line after its header, no signature marker
// line before its body signature, and a final newline.
func lossyTag(tag []byte, to formatcfg.ObjectFormat) bool {
	header, _, separated := bytes.Cut(tag, []byte("\n\n"))
	key := []byte(signatureHeader(to) + " ")
	var signature []byte
	var sawSignature, inSignature bool
	for line := range bytes.Lines(header) {
		switch {
		case inSignature && line[0] == ' ':
			signature = append(signature, line[1:]...)
			continue
		case bytes.HasPrefix(line, []byte("gpgsig")):
			value, ok := bytes.CutPrefix(line, key)
			if !ok || sawSignature {
				return true
			}
			signature = append(signature, value...)
			sawSignature, inSignature = true, true
			continue
		case sawSignature:
			return true
		}
	}
	if sawSignature && (len(signature) == 0 || signatureStart(signature) != 0) {
		return true
	}
	start := signatureStart(tag)
	signed := sawSignature || start < len(tag)
	return signed && (bytes.IndexByte(tag, 0) >= 0 || !separated || !bytes.HasSuffix(tag, []byte("\n")) || signatureStart(tag[:start]) < start)
}

func seedOIDs(sha256Source bool) (a, b string) {
	from, _ := formats(sha256Source)
	n := from.HexSize() / 2
	return strings.Repeat("a1", n), strings.Repeat("b2", n)
}

const (
	fuzzIdent  = "author A <a@example.com> 1700000000 +0000\ncommitter A <a@example.com> 1700000000 +0000\n"
	fuzzTagger = "type commit\ntag v1\ntagger A <a@example.com> 1700000000 +0000\n"
	fuzzSSHSig = "-----BEGIN SSH SIGNATURE-----\nsig\n-----END SSH SIGNATURE-----\n"
)

// header formats s as the value of a multi-line header.
func header(s string) string {
	return strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n ") + "\n"
}

func FuzzConvertCommit(f *testing.F) {
	for _, sha256Source := range []bool{false, true} {
		a, b := seedOIDs(sha256Source)
		tag := "object " + b + "\n" + fuzzTagger + "\nmerged\n" + fuzzSSHSig
		for _, raw := range []string{
			"tree " + a + "\n" + fuzzIdent + "\nmsg\n",
			"tree " + a + "\nparent " + b + "\nparent " + a + "\n" + fuzzIdent + "encoding UTF-8\n\nmsg\n",
			"tree " + a + "\n" + fuzzIdent + "gpgsig " + header(fuzzSSHSig) + "gpgsig-sha256 " + header(fuzzSSHSig) + "\nsigned\n",
			"tree " + a + "\nparent " + b + "\n" + fuzzIdent + "mergetag " + header(tag) + "\nmerge\n",
			"tree " + a + "\n" + fuzzIdent + "change-id ltkuklnnylqlqvsoytoztxmpxsmnlkuo\nx-base " + b + "\nx-meta first\n second\n\nmsg\n",
			"tree " + a + "\n" + fuzzIdent + "\n",
		} {
			f.Add([]byte(raw), sha256Source)
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte, sha256Source bool) {
		t.Parallel()
		checkRoundTrip(t, plumbing.CommitObject, raw, sha256Source)
	})
}

func FuzzConvertTag(f *testing.F) {
	for _, sha256Source := range []bool{false, true} {
		a, _ := seedOIDs(sha256Source)
		otherSig := "gpgsig-sha256 "
		if sha256Source {
			otherSig = "gpgsig "
		}
		for _, raw := range []string{
			"object " + a + "\n" + fuzzTagger + "\nrelease\n",
			"object " + a + "\n" + fuzzTagger + "\nrelease\x00data\n",
			"object " + a + "\n" + fuzzTagger + "\nrelease\n" + fuzzSSHSig,
			"object " + a + "\n" + fuzzTagger + otherSig + header(fuzzSSHSig) + "\nrelease\n",
			"object " + a + "\n" + fuzzTagger + otherSig + header(fuzzSSHSig) + "\nrelease\n" + fuzzSSHSig,
			"object " + a + "\n" + fuzzTagger + "\nrelease\n-----BEGIN PGP SIGNATURE-----\nsig\n-----END PGP SIGNATURE-----\n",
		} {
			f.Add([]byte(raw), sha256Source)
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte, sha256Source bool) {
		t.Parallel()
		checkRoundTrip(t, plumbing.TagObject, raw, sha256Source)
	})
}

func FuzzConvertTree(f *testing.F) {
	for _, sha256Source := range []bool{false, true} {
		from, _ := formats(sha256Source)
		id := func(c byte) string { return string(bytes.Repeat([]byte{c}, from.Size())) }
		for _, raw := range []string{
			"100644 README\x00" + id(1),
			"100644 README\x00" + id(1) + "120000 link\x00" + id(2) + "100755 run.sh\x00" + id(3) + "40000 sub\x00" + id(4),
			"160000 module\x00" + id(5),
		} {
			f.Add([]byte(raw), sha256Source)
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte, sha256Source bool) {
		t.Parallel()
		checkRoundTrip(t, plumbing.TreeObject, raw, sha256Source)
	})
}
