package core

import (
	"path/filepath"
	"testing"
)

func TestPathsOverlap(t *testing.T) {
	sep := string(filepath.Separator)
	p := func(s ...string) string { return sep + filepath.Join(s...) }
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{p("mnt", "anime"), p("mnt", "anime", "homelydrive"), true},
		{p("mnt", "anime", "homelydrive"), p("mnt", "anime"), true},
		{p("mnt", "anime"), p("mnt", "anime"), true},
		{p("mnt", "anime", "filme"), p("mnt", "anime", "homelydrive"), false},
		{p("mnt", "anime2"), p("mnt", "anime"), false},
		{sep, p("var", "lib", "homelydrive"), true},
	} {
		if got := pathsOverlap(c.a, c.b); got != c.want {
			t.Errorf("%s / %s: %v", c.a, c.b, got)
		}
	}
}
