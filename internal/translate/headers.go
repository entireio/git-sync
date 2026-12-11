package translate

import (
	"slices"
	"strings"
)

// The notes commit a conversion writes records its Headers in these
// trailer lines. A back-sync must convert those headers the same way, or
// the commits it translates would not convert back.
const (
	copyHeaderTrailer      = "Copy-Commit-Header: "
	translateHeaderTrailer = "Translate-Commit-Header: "
)

// Trailers returns the lines that record h in a notes commit message,
// after a blank line. It returns "" when h accepts only
// DefaultCopyHeaders, so such a conversion writes the same notes commit as
// a release that recorded no lists.
func (h Headers) Trailers() string {
	copied, translated := h.normalized()
	if len(copied) == 0 && len(translated) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	for _, name := range copied {
		b.WriteString(copyHeaderTrailer + name + "\n")
	}
	for _, name := range translated {
		b.WriteString(translateHeaderTrailer + name + "\n")
	}
	return b.String()
}

// ParseHeaderTrailers returns the Headers a notes commit message records.
// recorded is false when the message holds no such lines. A release before
// this one recorded none, whatever lists it was given.
func ParseHeaderTrailers(message string) (h Headers, recorded bool) {
	for line := range strings.Lines(message) {
		line = strings.TrimSuffix(line, "\n")
		if name, ok := strings.CutPrefix(line, copyHeaderTrailer); ok {
			h.Copy = append(h.Copy, name)
			recorded = true
		}
		if name, ok := strings.CutPrefix(line, translateHeaderTrailer); ok {
			h.Translate = append(h.Translate, name)
			recorded = true
		}
	}
	return h, recorded
}

// Same reports whether h and o accept the same headers in the same way.
// Order, repeats and DefaultCopyHeaders do not count.
func (h Headers) Same(o Headers) bool {
	hc, ht := h.normalized()
	oc, ot := o.normalized()
	return slices.Equal(hc, oc) && slices.Equal(ht, ot)
}

// normalized returns the sorted, distinct names h copies beyond
// DefaultCopyHeaders, and those it translates.
func (h Headers) normalized() (copied, translated []string) {
	copied = slices.DeleteFunc(slices.Clone(h.Copy), func(name string) bool {
		return slices.Contains(DefaultCopyHeaders, name)
	})
	slices.Sort(copied)
	translated = slices.Clone(h.Translate)
	slices.Sort(translated)
	return slices.Compact(copied), slices.Compact(translated)
}
