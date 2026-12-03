package core

import (
	"os"
	"path/filepath"

	"github.com/erikedits/homelydrive/internal/server/fsname"
)

// TempFor returns a temporary file location on the disk that will hold rel,
// so the finished file can be moved into place without copying (WebDAV).
func (c *Core) TempFor(a *Access, rel string) (path string, rootIdx int, err error) {
	if err := c.requireWrite(a); err != nil {
		return "", 0, err
	}
	rel, err = fsname.SanitizePath(rel)
	if err != nil || rel == "" {
		return "", 0, badRequest("Ungültiger Pfad.")
	}
	full := a.Full(rel)
	parent, _ := fsname.Split(full)
	idx := -1
	if _, i, err := a.Space.Union.Stat(full); err == nil {
		idx = i
	} else if idx, err = a.Space.Union.PickRoot(parent, 0); err != nil {
		return "", 0, mapFSErr(err)
	}
	dir := a.Space.Union.Roots[idx].TempDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	return filepath.Join(dir, randomToken(12)+".dav"), idx, nil
}

// PutTemp moves a completely written temporary file to rel, replacing an
// existing file (WebDAV PUT semantics), and indexes it.
func (c *Core) PutTemp(a *Access, rel, tmp string, rootIdx int) error {
	return c.PutTempWith(a, rel, tmp, rootIdx, PutOptions{Via: "webdav"})
}
