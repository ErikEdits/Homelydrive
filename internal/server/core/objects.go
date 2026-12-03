package core

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/erikedits/homelydrive/internal/server/fsname"
	"github.com/erikedits/homelydrive/internal/server/storage"
)

// ----- Support for the S3 interface -----

// Object is a file as the S3 interface sees it.
type Object struct {
	Path      string // relative to the access
	Size      int64
	MTime     int64
	ETag      string // without quotes
	Mime      string
	MTimeMeta string // exact modification time as the client sent it, if known
}

// ListObjects returns up to limit files (no folders) at any depth below dir
// whose path comes after from (or is from, if inclusive), in byte order of
// their paths, which is the order S3 lists keys in. from is only compared,
// so it may be any string.
func (c *Core) ListObjects(a *Access, dir, from string, inclusive bool, limit int) ([]Object, error) {
	dir, err := relPath(dir)
	if err != nil {
		return nil, err
	}
	full := a.Full(dir)
	q := `SELECT f.path, f.size, f.mtime, f.mime, COALESCE(e.etag, ''), COALESCE(e.size, -1), COALESCE(e.mtime, -1)
		FROM files f LEFT JOIN s3_etags e ON e.space_id = f.space_id AND e.path = f.path
		WHERE f.space_id = ? AND f.is_dir = 0 AND f.path >= ?`
	start := ""
	if full != "" {
		start = full + "/"
	}
	if from != "" {
		if f := a.Full(from); f > start || (f == start && !inclusive) {
			start = f
			if !inclusive {
				q = strings.Replace(q, "f.path >= ?", "f.path > ?", 1)
			}
		}
	}
	args := []any{a.Space.ID, start}
	if full != "" {
		q += ` AND f.path < ?`
		args = append(args, full+"0")
	}
	rows, err := c.DB.Query(q+` ORDER BY f.path LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Object
	for rows.Next() {
		var o Object
		var etag string
		var esize, emtime int64
		if err := rows.Scan(&o.Path, &o.Size, &o.MTime, &o.Mime, &etag, &esize, &emtime); err != nil {
			return nil, err
		}
		o.ETag = objectETag(o.Path, o.Size, o.MTime, etag, esize, emtime)
		o.Path = a.Rel(o.Path)
		out = append(out, o)
	}
	return out, rows.Err()
}

// StatObject returns one file.
func (c *Core) StatObject(a *Access, rel string) (Object, error) {
	rel, err := relPath(rel)
	if err != nil || rel == "" {
		return Object{}, ErrNotFound
	}
	full := a.Full(rel)
	r, err := c.statRow(a.Space, full)
	if err != nil {
		return Object{}, err
	}
	if r.IsDir {
		return Object{}, ErrNotFound
	}
	var etag, meta string
	esize, emtime := int64(-1), int64(-1)
	c.DB.QueryRow(`SELECT etag, size, mtime, mtime_meta FROM s3_etags WHERE space_id = ? AND path = ?`, a.Space.ID, full).Scan(&etag, &esize, &emtime, &meta)
	o := Object{Path: rel, Size: r.Size, MTime: r.MTime, Mime: r.Mime, ETag: objectETag(full, r.Size, r.MTime, etag, esize, emtime)}
	if esize == r.Size && emtime == r.MTime {
		o.MTimeMeta = meta
	}
	return o, nil
}

// objectETag is the stored MD5 of a file written over S3. Other files get a
// stable made-up tag in the multipart form "<hex>-1", which clients know is
// not an MD5 of the content.
func objectETag(full string, size, mtime int64, etag string, esize, emtime int64) string {
	if etag != "" && esize == size && emtime == mtime {
		return etag
	}
	h := md5.Sum([]byte(fmt.Sprintf("%s|%d|%d", full, size, mtime)))
	return hex.EncodeToString(h[:]) + "-1"
}

// SetETag remembers the S3 ETag of a file just written and the exact
// modification time its client sent ("" for etag forgets both).
func (c *Core) SetETag(a *Access, rel, etag, mtimeMeta string) {
	full := a.Full(rel)
	if etag == "" {
		c.DB.Exec(`DELETE FROM s3_etags WHERE space_id = ? AND path = ?`, a.Space.ID, full)
		return
	}
	r, err := c.getRow(a.Space.ID, full)
	if err != nil {
		return
	}
	c.DB.Exec(`INSERT INTO s3_etags(space_id, path, size, mtime, etag, mtime_meta) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(space_id, path) DO UPDATE SET size = excluded.size, mtime = excluded.mtime, etag = excluded.etag, mtime_meta = excluded.mtime_meta`,
		a.Space.ID, full, r.Size, r.MTime, etag, mtimeMeta)
}

// PutOptions describe a file finished by PutTempWith.
type PutOptions struct {
	SHA256 string    // checksum if known, saves hashing it again
	MTime  time.Time // modification time to keep, zero for now
	Via    string    // shown in the activity log ("webdav", "s3")
}

// MkdirAll creates the folder rel and all missing folders above it.
func (c *Core) MkdirAll(a *Access, rel string) error {
	if err := c.requireWrite(a); err != nil {
		return err
	}
	rel, err := fsname.SanitizePath(rel)
	if err != nil {
		return badRequest("Ungültiger Pfad.")
	}
	if rel == "" {
		return nil
	}
	full := a.Full(rel)
	if fi, _, err := a.Space.Union.Stat(full); err == nil {
		if !fi.IsDir() {
			return ErrExists
		}
		return nil
	}
	if err := a.Space.Union.Mkdir(full); err != nil && !errors.Is(err, fs.ErrExist) {
		return mapFSErr(err)
	}
	c.indexPathChain(a.Space, full)
	parent, _ := fsname.Split(full)
	c.publishChange(a.Space.ID, parent)
	return nil
}

// SetMTime changes the modification time of a file, as sync tools do to
// keep the time of the original. meta is the time as the client wrote it.
func (c *Core) SetMTime(a *Access, rel string, t time.Time, meta string) error {
	if err := c.requireWrite(a); err != nil {
		return err
	}
	rel, err := relPath(rel)
	if err != nil || rel == "" {
		return badRequest("Ungültiger Pfad.")
	}
	full := a.Full(rel)
	r, err := c.statRow(a.Space, full)
	if err != nil {
		return err
	}
	_, i, err := a.Space.Union.Stat(full)
	if err != nil {
		return ErrNotFound
	}
	if err := os.Chtimes(a.Space.Union.Abs(i, full), t, t); err != nil {
		return mapFSErr(err)
	}
	fi, err := os.Stat(a.Space.Union.Abs(i, full))
	if err != nil {
		return mapFSErr(err)
	}
	ms := fi.ModTime().UnixMilli()
	c.DB.Exec(`UPDATE files SET mtime = ?, sort_time = CASE WHEN sort_time = mtime THEN ? ELSE sort_time END WHERE id = ?`, ms, ms, r.ID)
	c.DB.Exec(`UPDATE s3_etags SET mtime = ?, mtime_meta = ? WHERE space_id = ? AND path = ? AND mtime = ?`, ms, meta, a.Space.ID, full, r.MTime)
	return nil
}

// PutTempWith moves a completely written temporary file to rel like PutTemp.
func (c *Core) PutTempWith(a *Access, rel, tmp string, rootIdx int, opt PutOptions) error {
	if err := c.requireWrite(a); err != nil {
		os.Remove(tmp)
		return err
	}
	rel, err := fsname.SanitizePath(rel)
	if err != nil || rel == "" {
		os.Remove(tmp)
		return badRequest("Ungültiger Pfad.")
	}
	full := a.Full(rel)
	parent, name := fsname.Split(full)
	if !opt.MTime.IsZero() {
		os.Chtimes(tmp, opt.MTime, opt.MTime)
	}
	fi, err := os.Stat(tmp)
	if err != nil {
		return err
	}
	var old int64
	oldIdx := -1
	if ofi, i, err := a.Space.Union.Stat(full); err == nil {
		if ofi.IsDir() {
			os.Remove(tmp)
			return ErrExists
		}
		old, oldIdx = ofi.Size(), i
	}
	if err := c.checkQuota(a.Space, fi.Size()-old); err != nil {
		os.Remove(tmp)
		return err
	}
	dst := a.Space.Union.Abs(rootIdx, full)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := storage.MoveFile(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	if oldIdx >= 0 && oldIdx != rootIdx {
		os.Remove(a.Space.Union.Abs(oldIdx, full))
	}
	fi, _ = os.Stat(dst)
	c.ensureDirRows(a.Space, parent)
	c.insertRow(c.DB, a.Space, full, storage.Entry{Name: name, Size: fi.Size(), MTime: fi.ModTime().UnixMilli()}, opt.SHA256)
	c.kickIndexer()
	c.logActivity(a.User, a.Label, a.Space.ID, "upload", full, opt.Via)
	c.publishChange(a.Space.ID, parent)
	c.afterWrite(a.Space)
	return nil
}
