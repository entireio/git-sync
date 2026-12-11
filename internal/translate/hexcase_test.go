package translate

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
)

func TestConvert_RejectsNonLowercaseObjectIDs(t *testing.T) {
	t.Parallel()

	identity := func(h plumbing.Hash, _ bool) (plumbing.Hash, error) { return h, nil }
	const sig = "author A <a@example.com> 0 +0000\ncommitter A <a@example.com> 0 +0000\n"
	const tagBody = "type commit\ntag v1\ntagger A <a@example.com> 0 +0000\n\nmsg\n"
	formats := []struct {
		name     string
		from, to formatcfg.ObjectFormat
	}{
		{"sha1 to sha256", formatcfg.SHA1, formatcfg.SHA256},
		{"sha256 to sha1", formatcfg.SHA256, formatcfg.SHA1},
	}
	for _, f := range formats {
		lower := strings.Repeat("ab", f.from.Size())
		mixed := "AB" + lower[2:]
		objects := func(oid string) map[string]struct {
			typ plumbing.ObjectType
			raw string
		} {
			return map[string]struct {
				typ plumbing.ObjectType
				raw string
			}{
				"tree line":         {plumbing.CommitObject, "tree " + oid + "\n" + sig + "\nmsg\n"},
				"parent line":       {plumbing.CommitObject, "tree " + lower + "\nparent " + oid + "\n" + sig + "\nmsg\n"},
				"translated header": {plumbing.CommitObject, "tree " + lower + "\n" + sig + "x-base " + oid + "\n\nmsg\n"},
				"mergetag object":   {plumbing.CommitObject, "tree " + lower + "\n" + sig + "mergetag object " + oid + "\n type commit\n tag v1\n\nmsg\n"},
				"tag object":        {plumbing.TagObject, "object " + oid + "\n" + tagBody},
			}
		}
		headers := Headers{Translate: []string{"x-base"}}
		for name, obj := range objects(mixed) {
			t.Run(f.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				_, err := ConvertObject(obj.typ, []byte(obj.raw), f.from, f.to, headers, identity)
				if err == nil || !strings.Contains(err.Error(), "not lowercase hex") {
					t.Fatalf("got %v, want an error saying the object ID is not lowercase hex", err)
				}
			})
		}
		for name, obj := range objects(lower) {
			t.Run(f.name+"/lowercase "+name, func(t *testing.T) {
				t.Parallel()
				got, err := ConvertObject(obj.typ, []byte(obj.raw), f.from, f.to, headers, identity)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != obj.raw {
					t.Fatalf("got %q, want the input unchanged %q", got, obj.raw)
				}
			})
		}
	}
}
