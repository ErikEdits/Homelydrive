package s3

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/erikedits/homelydrive/internal/server/core"
)

// Multipart uploads keep their parts in a folder next to the temporary file
// of the object on the disk that will hold it; completing joins them there.

type upload struct {
	ID      string
	Object  string
	Dir     string
	RootIdx int
	MTime   int64
	Created int64
}

func (u *upload) tmp() string { return strings.TrimSuffix(u.Dir, ".parts") }

func (h *Handler) loadUpload(a *auth, id, rel string) (*upload, *apiError) {
	u := &upload{}
	err := h.C.DB.QueryRow(`SELECT id, object, dir, root_idx, mtime, created_at FROM s3_uploads WHERE id = ? AND key_id = ?`, id, a.key.ID).
		Scan(&u.ID, &u.Object, &u.Dir, &u.RootIdx, &u.MTime, &u.Created)
	if err != nil || (rel != "" && u.Object != rel) {
		return nil, errNoSuchUpload
	}
	return u, nil
}

func (h *Handler) createUpload(w http.ResponseWriter, r *http.Request, a *auth, rel, key string) {
	if e := drain(r, a); e != nil {
		h.fail(w, r, e)
		return
	}
	tmp, idx, err := h.C.TempFor(a.access, rel)
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchBucket))
		return
	}
	dir := tmp + ".parts"
	if err := os.MkdirAll(dir, 0o750); err != nil {
		h.fail(w, r, errInternal)
		return
	}
	var mtime int64
	if t := parseMTime(r.Header.Get("X-Amz-Meta-Mtime")); !t.IsZero() {
		mtime = t.UnixMilli()
	}
	id := strings.ToLower(requestID() + requestID())
	if _, err := h.C.DB.Exec(`INSERT INTO s3_uploads(id, key_id, object, dir, root_idx, mtime, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, a.key.ID, rel, dir, idx, mtime, time.Now().UnixMilli()); err != nil {
		os.RemoveAll(dir)
		h.fail(w, r, errInternal)
		return
	}
	bucket, _, _ := strings.Cut(rel, "/")
	writeXML(w, http.StatusOK, initiateXML{Bucket: bucket, Key: key, UploadID: id})
}

func (h *Handler) uploadPart(w http.ResponseWriter, r *http.Request, a *auth, rel string) {
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		h.fail(w, r, newErr(http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive"))
		return
	}
	u, e := h.loadUpload(a, q.Get("uploadId"), rel)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	if !a.key.CanWrite {
		h.fail(w, r, errAccessDenied)
		return
	}
	var rd io.Reader
	var size int64
	copying := r.Header.Get("X-Amz-Copy-Source") != ""
	if copying {
		// UploadPartCopy: a byte range of another object.
		srcRel, e := copySource(r)
		if e != nil {
			h.fail(w, r, e)
			return
		}
		of, err := h.C.Open(a.access, srcRel, false)
		if err != nil {
			h.fail(w, r, fromCore(err, errNoSuchKey))
			return
		}
		defer of.File.Close()
		start, end := int64(0), of.Info.Size()-1
		if v := r.Header.Get("X-Amz-Copy-Source-Range"); v != "" {
			s, t, ok := strings.Cut(strings.TrimPrefix(v, "bytes="), "-")
			start, err = strconv.ParseInt(s, 10, 64)
			end2, err2 := strconv.ParseInt(t, 10, 64)
			if !ok || err != nil || err2 != nil || start < 0 || end2 < start || end2 >= of.Info.Size() {
				h.fail(w, r, newErr(http.StatusBadRequest, "InvalidArgument", "The x-amz-copy-source-range value is invalid"))
				return
			}
			end = end2
		}
		if e := drain(r, a); e != nil {
			h.fail(w, r, e)
			return
		}
		size = end - start + 1
		rd = io.NewSectionReader(of.File, start, size)
	} else {
		var e *apiError
		rd, size, e = body(r, a)
		if e != nil {
			h.fail(w, r, e)
			return
		}
		if size < 0 {
			h.fail(w, r, errMissingLength)
			return
		}
	}
	part := filepath.Join(u.Dir, strconv.Itoa(n))
	f, err := os.Create(part + ".tmp")
	if err != nil {
		h.fail(w, r, errNoSuchUpload)
		return
	}
	m := md5.New()
	written, err := io.Copy(f, io.TeeReader(rd, m))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && written != size {
		err = errIncomplete
	}
	if err == nil {
		err = os.Rename(part+".tmp", part)
	}
	if err != nil {
		os.Remove(part + ".tmp")
		h.fail(w, r, fromCore(err, errIncomplete))
		return
	}
	etag := hex.EncodeToString(m.Sum(nil))
	h.C.DB.Exec(`INSERT INTO s3_parts(upload_id, part, size, etag) VALUES (?, ?, ?, ?)
		ON CONFLICT(upload_id, part) DO UPDATE SET size = excluded.size, etag = excluded.etag`, u.ID, n, written, etag)
	if copying {
		writeXML(w, http.StatusOK, copyPartXML{LastModified: isoTime(time.Now().UnixMilli()), ETag: quote(etag)})
		return
	}
	w.Header().Set("ETag", quote(etag))
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) completeUpload(w http.ResponseWriter, r *http.Request, a *auth, rel, key string) {
	u, e := h.loadUpload(a, r.URL.Query().Get("uploadId"), rel)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	rd, _, e := body(r, a)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	data, err := io.ReadAll(io.LimitReader(rd, 4<<20))
	if err != nil {
		h.fail(w, r, fromCore(err, errMalformedXML))
		return
	}
	var req struct {
		Parts []struct {
			PartNumber int
			ETag       string
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(data, &req); err != nil || len(req.Parts) == 0 {
		h.fail(w, r, errMalformedXML)
		return
	}
	stored := map[int]string{}
	rows, err := h.C.DB.Query(`SELECT part, etag FROM s3_parts WHERE upload_id = ?`, u.ID)
	if err != nil {
		h.fail(w, r, errInternal)
		return
	}
	for rows.Next() {
		var n int
		var etag string
		rows.Scan(&n, &etag)
		stored[n] = etag
	}
	rows.Close()
	sum := md5.New()
	files := make([]string, 0, len(req.Parts))
	for i, p := range req.Parts {
		if i > 0 && p.PartNumber <= req.Parts[i-1].PartNumber {
			h.fail(w, r, errPartOrder)
			return
		}
		etag := strings.ToLower(strings.Trim(strings.TrimSpace(p.ETag), `"`))
		if stored[p.PartNumber] == "" || stored[p.PartNumber] != etag {
			h.fail(w, r, errInvalidPart)
			return
		}
		b, _ := hex.DecodeString(etag)
		sum.Write(b)
		files = append(files, filepath.Join(u.Dir, strconv.Itoa(p.PartNumber)))
	}
	etag := hex.EncodeToString(sum.Sum(nil)) + "-" + strconv.Itoa(len(req.Parts))

	// Joining big uploads takes a while. Like S3, answer 200 at once and
	// send spaces until the result is known, so that clients and proxies
	// (Cloudflare gives up after 100 s) keep waiting.
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	io.WriteString(w, xml.Header)
	flush()
	done := make(chan error, 1)
	go func() { done <- h.assemble(a, u, files, etag) }()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				ae := fromCore(err, errNoSuchUpload)
				xml.NewEncoder(w).Encode(errorXML{Code: ae.Code, Message: ae.Message, Resource: r.URL.Path, RequestID: w.Header().Get("x-amz-request-id")})
				return
			}
			bucket, _, _ := strings.Cut(rel, "/")
			xml.NewEncoder(w).Encode(completeXML{Location: "/" + bucket + "/" + key, Bucket: bucket, Key: key, ETag: quote(etag)})
			return
		case <-tick.C:
			io.WriteString(w, " ")
			flush()
		}
	}
}

// assemble joins the parts into the object.
func (h *Handler) assemble(a *auth, u *upload, files []string, etag string) error {
	out, err := os.OpenFile(u.tmp(), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	for _, p := range files {
		f, err := os.Open(p)
		if err != nil {
			out.Close()
			os.Remove(u.tmp())
			return errInvalidPart
		}
		_, err = io.Copy(out, f)
		f.Close()
		if err != nil {
			out.Close()
			os.Remove(u.tmp())
			return err
		}
	}
	if err := out.Close(); err != nil {
		os.Remove(u.tmp())
		return err
	}
	var mtime time.Time
	if u.MTime > 0 {
		mtime = time.UnixMilli(u.MTime)
	}
	if err := h.C.PutTempWith(a.access, u.Object, u.tmp(), u.RootIdx, core.PutOptions{MTime: mtime, Via: "s3"}); err != nil {
		return err
	}
	h.C.SetETag(a.access, u.Object, etag)
	h.removeUpload(u)
	return nil
}

func (h *Handler) abortUpload(w http.ResponseWriter, r *http.Request, a *auth, rel string) {
	u, e := h.loadUpload(a, r.URL.Query().Get("uploadId"), rel)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	h.removeUpload(u)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) removeUpload(u *upload) {
	os.RemoveAll(u.Dir)
	os.Remove(u.tmp())
	h.C.DB.Exec(`DELETE FROM s3_uploads WHERE id = ?`, u.ID)
}

func (h *Handler) listParts(w http.ResponseWriter, r *http.Request, a *auth, rel string) {
	q := r.URL.Query()
	u, e := h.loadUpload(a, q.Get("uploadId"), rel)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	marker, _ := strconv.Atoi(q.Get("part-number-marker"))
	maxParts := 1000
	if v, err := strconv.Atoi(q.Get("max-parts")); err == nil && v >= 0 && v < maxParts {
		maxParts = v
	}
	rows, err := h.C.DB.Query(`SELECT part, size, etag FROM s3_parts WHERE upload_id = ? AND part > ? ORDER BY part LIMIT ?`, u.ID, marker, maxParts+1)
	if err != nil {
		h.fail(w, r, errInternal)
		return
	}
	defer rows.Close()
	_, key, _ := strings.Cut(rel, "/")
	bucket, _, _ := strings.Cut(rel, "/")
	res := listPartsXML{Bucket: bucket, Key: key, UploadID: u.ID, PartNumberMarker: marker, MaxParts: maxParts, StorageClass: "STANDARD"}
	for rows.Next() {
		var p partXML
		var etag string
		rows.Scan(&p.PartNumber, &p.Size, &etag)
		if len(res.Parts) == maxParts {
			res.IsTruncated = true
			break
		}
		p.ETag = quote(etag)
		if fi, err := os.Stat(filepath.Join(u.Dir, strconv.Itoa(p.PartNumber))); err == nil {
			p.LastModified = isoTime(fi.ModTime().UnixMilli())
		}
		res.Parts = append(res.Parts, p)
		res.NextPartNumberMarker = p.PartNumber
	}
	writeXML(w, http.StatusOK, res)
}

func (h *Handler) listUploads(w http.ResponseWriter, r *http.Request, a *auth, bucket string) {
	prefix := r.URL.Query().Get("prefix")
	rows, err := h.C.DB.Query(`SELECT id, object, created_at FROM s3_uploads WHERE key_id = ? AND object >= ? AND object < ? ORDER BY object, created_at LIMIT 1000`,
		a.key.ID, bucket+"/", bucket+"0")
	if err != nil {
		h.fail(w, r, errInternal)
		return
	}
	defer rows.Close()
	res := listUploadsXML{Bucket: bucket, MaxUploads: 1000, Prefix: prefix}
	for rows.Next() {
		var id, object string
		var created int64
		rows.Scan(&id, &object, &created)
		key := strings.TrimPrefix(object, bucket+"/")
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		res.Uploads = append(res.Uploads, uploadXML{Key: key, UploadID: id, Initiated: isoTime(created), StorageClass: "STANDARD",
			Initiator: owner(a), Owner: owner(a)})
	}
	writeXML(w, http.StatusOK, res)
}

// Cleanup removes multipart uploads that were started a week ago and
// never finished.
func (h *Handler) Cleanup() {
	cutoff := time.Now().Add(-7 * 24 * time.Hour).UnixMilli()
	rows, err := h.C.DB.Query(`SELECT id, dir FROM s3_uploads WHERE created_at < ?`, cutoff)
	if err != nil {
		return
	}
	var old []upload
	for rows.Next() {
		var u upload
		rows.Scan(&u.ID, &u.Dir)
		old = append(old, u)
	}
	rows.Close()
	for i := range old {
		h.removeUpload(&old[i])
	}
}

type initiateXML struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
	Bucket   string
	Key      string
	UploadID string `xml:"UploadId"`
}

type completeXML struct {
	XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
	Location string
	Bucket   string
	Key      string
	ETag     string
}

type copyPartXML struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
	LastModified string
	ETag         string
}

type partXML struct {
	PartNumber   int
	LastModified string
	ETag         string
	Size         int64
}

type listPartsXML struct {
	XMLName              xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
	Bucket               string
	Key                  string
	UploadID             string `xml:"UploadId"`
	StorageClass         string
	PartNumberMarker     int
	NextPartNumberMarker int
	MaxParts             int
	IsTruncated          bool
	Parts                []partXML `xml:"Part"`
}

type uploadXML struct {
	Key          string
	UploadID     string `xml:"UploadId"`
	Initiator    ownerXML
	Owner        ownerXML
	StorageClass string
	Initiated    string
}

type listUploadsXML struct {
	XMLName     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
	Bucket      string
	KeyMarker   string
	Prefix      string
	MaxUploads  int
	IsTruncated bool
	Uploads     []uploadXML `xml:"Upload"`
}
