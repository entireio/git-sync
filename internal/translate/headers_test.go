package translate

import (
	"testing"
)

func TestHeaders_TrailersRoundTrip(t *testing.T) {
	t.Parallel()

	h := Headers{Copy: []string{"x-b", "x-a", "x-a"}, Translate: []string{"base"}}
	trailers := h.Trailers()
	want := "\nCopy-Commit-Header: x-a\nCopy-Commit-Header: x-b\nTranslate-Commit-Header: base\n"
	if trailers != want {
		t.Fatalf("Trailers() = %q, want %q", trailers, want)
	}

	got, recorded := ParseHeaderTrailers("git-sync convert-sha256: SHA1 origin notes\n" + trailers)
	if !recorded {
		t.Fatal("ParseHeaderTrailers found no header lists")
	}
	if !got.Same(h) {
		t.Errorf("ParseHeaderTrailers = %+v, want the same lists as %+v", got, h)
	}
}

func TestHeaders_TrailersEmptyForDefaults(t *testing.T) {
	t.Parallel()

	for _, h := range []Headers{{}, {Copy: DefaultCopyHeaders}} {
		if got := h.Trailers(); got != "" {
			t.Errorf("%+v.Trailers() = %q, want none", h, got)
		}
	}
	if _, recorded := ParseHeaderTrailers("git-sync convert-sha256: SHA1 origin notes\n"); recorded {
		t.Error("a message without header lines reports recorded lists")
	}
}

func TestHeaders_Same(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		a, b Headers
		want bool
	}{
		{Headers{}, Headers{Copy: []string{"change-id"}}, true},
		{Headers{Copy: []string{"a", "b"}}, Headers{Copy: []string{"b", "a", "a"}}, true},
		{Headers{Copy: []string{"a"}}, Headers{Translate: []string{"a"}}, false},
		{Headers{Copy: []string{"a"}}, Headers{}, false},
		{Headers{Translate: []string{"a"}}, Headers{Translate: []string{"a", "b"}}, false},
	} {
		if got := tc.a.Same(tc.b); got != tc.want {
			t.Errorf("%+v.Same(%+v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
