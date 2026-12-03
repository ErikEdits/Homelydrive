// Package s3 is an S3-compatible interface to the folder of a service key.
// Buckets are the top-level folders of that folder and object keys are the
// paths below them, so everything stays visible as normal files in
// Homelydrive. Requests use path style: http://host:8421/bucket/key.
package s3

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/erikedits/homelydrive/internal/server/core"
	"github.com/erikedits/homelydrive/internal/server/fsname"
)

const xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"

// Handler serves the S3 API.
type Handler struct {
	C   *core.Core
	Log *slog.Logger
	// Lookup finds a service key and the folder it may use.
	Lookup func(r *http.Request, accessKey string) (*core.ServiceKey, *core.Access, error)
	// Failed is told about requests with an unknown key or a wrong signature.
	Failed func(r *http.Request)
	// Used is told about every successfully signed request.
	Used func(r *http.Request, k *core.ServiceKey)
	Now  func() time.Time
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("x-amz-request-id", requestID())
	w.Header().Set("Server", "Homelydrive")
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	a, e := authenticate(r, now, func(ak string) (*core.ServiceKey, *core.Access, error) { return h.Lookup(r, ak) })
	if e != nil {
		if (e == errSignature || e == errAccessKey) && h.Failed != nil {
			h.Failed(r)
		}
		h.fail(w, r, e)
		return
	}
	if h.Used != nil {
		h.Used(r, a.key)
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case bucket == "":
		if r.Method != http.MethodGet {
			h.fail(w, r, errMethod)
			return
		}
		h.listBuckets(w, r, a)
	case !validBucket(bucket):
		h.fail(w, r, errBucketName)
	case key == "":
		h.bucket(w, r, a, bucket)
	default:
		h.object(w, r, a, bucket, key)
	}
}

func (h *Handler) bucket(w http.ResponseWriter, r *http.Request, a *auth, bucket string) {
	q := r.URL.Query()
	if r.Method == http.MethodPut && len(q) == 0 {
		h.createBucket(w, r, a, bucket)
		return
	}
	if !h.bucketExists(a, bucket) {
		h.fail(w, r, errNoSuchBucket)
		return
	}
	switch r.Method {
	case http.MethodHead:
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		switch {
		case q.Has("location"):
			writeXML(w, http.StatusOK, locationXML{})
		case q.Has("versioning"):
			writeXML(w, http.StatusOK, versioningXML{})
		case q.Has("uploads"):
			h.listUploads(w, r, a, bucket)
		case q.Has("acl"):
			writeXML(w, http.StatusOK, newACL(a))
		case q.Has("object-lock"):
			h.fail(w, r, newErr(http.StatusNotFound, "ObjectLockConfigurationNotFoundError", "Object Lock configuration does not exist for this bucket"))
		case q.Has("encryption"):
			h.fail(w, r, newErr(http.StatusNotFound, "ServerSideEncryptionConfigurationNotFoundError", "The server side encryption configuration was not found"))
		case q.Has("tagging"):
			h.fail(w, r, newErr(http.StatusNotFound, "NoSuchTagSet", "The TagSet does not exist"))
		case q.Has("lifecycle"):
			h.fail(w, r, newErr(http.StatusNotFound, "NoSuchLifecycleConfiguration", "The lifecycle configuration does not exist"))
		case q.Has("policy"):
			h.fail(w, r, newErr(http.StatusNotFound, "NoSuchBucketPolicy", "The bucket policy does not exist"))
		case q.Has("cors"):
			h.fail(w, r, newErr(http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist"))
		case unsupported(q):
			h.fail(w, r, errNotImplemented)
		default:
			h.list(w, r, a, bucket, q.Get("list-type") == "2")
		}
	case http.MethodDelete:
		if len(q) > 0 {
			h.fail(w, r, errNotImplemented)
			return
		}
		objs, err := h.C.ListObjects(a.access, bucket, "", true, 1)
		if err != nil {
			h.fail(w, r, fromCore(err, errNoSuchBucket))
			return
		}
		if len(objs) > 0 {
			h.fail(w, r, errBucketNotEmpty)
			return
		}
		if err := h.C.Delete(a.access, []string{bucket}); err != nil {
			h.fail(w, r, fromCore(err, errNoSuchBucket))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		if q.Has("delete") {
			h.deleteObjects(w, r, a, bucket)
			return
		}
		h.fail(w, r, errNotImplemented)
	case http.MethodPut:
		// acl, versioning, tagging, ... are accepted without effect.
		drain(r, a)
		w.WriteHeader(http.StatusOK)
	default:
		h.fail(w, r, errMethod)
	}
}

func (h *Handler) object(w http.ResponseWriter, r *http.Request, a *auth, bucket, key string) {
	q := r.URL.Query()
	rel, ok := objectRel(bucket, key)
	if !h.bucketExists(a, bucket) {
		h.fail(w, r, errNoSuchBucket)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch {
		case q.Has("uploadId") && r.Method == http.MethodGet:
			h.listParts(w, r, a, rel)
		case q.Has("tagging"):
			writeXML(w, http.StatusOK, taggingXML{})
		case q.Has("acl"):
			writeXML(w, http.StatusOK, newACL(a))
		case !ok:
			h.fail(w, r, errNoSuchKey)
		default:
			h.getObject(w, r, a, rel)
		}
	case http.MethodPut:
		switch {
		case !ok:
			h.fail(w, r, errKeyName)
		case q.Has("partNumber") && q.Has("uploadId"):
			h.uploadPart(w, r, a, rel)
		case q.Has("tagging"), q.Has("acl"):
			drain(r, a)
			w.WriteHeader(http.StatusOK)
		case r.Header.Get("X-Amz-Copy-Source") != "":
			h.copyObject(w, r, a, rel)
		default:
			h.putObject(w, r, a, rel, strings.HasSuffix(key, "/"))
		}
	case http.MethodDelete:
		switch {
		case q.Has("uploadId"):
			h.abortUpload(w, r, a, rel)
		case !ok:
			w.WriteHeader(http.StatusNoContent)
		default:
			if e := h.deleteKey(a, rel, strings.HasSuffix(key, "/")); e != nil {
				h.fail(w, r, e)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	case http.MethodPost:
		switch {
		case !ok:
			h.fail(w, r, errKeyName)
		case q.Has("uploads"):
			h.createUpload(w, r, a, rel, key)
		case q.Has("uploadId"):
			h.completeUpload(w, r, a, rel, key)
		default:
			h.fail(w, r, errNotImplemented)
		}
	default:
		h.fail(w, r, errMethod)
	}
}

// ----- buckets -----

func (h *Handler) listBuckets(w http.ResponseWriter, r *http.Request, a *auth) {
	entries, err := h.C.List(a.access, "")
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchBucket))
		return
	}
	res := listBucketsXML{Owner: owner(a)}
	for _, e := range entries {
		if e.IsDir && validBucket(e.Name) {
			res.Buckets = append(res.Buckets, bucketXML{Name: e.Name, CreationDate: isoTime(e.MTime)})
		}
	}
	writeXML(w, http.StatusOK, res)
}

func (h *Handler) createBucket(w http.ResponseWriter, r *http.Request, a *auth, bucket string) {
	if e := drain(r, a); e != nil {
		h.fail(w, r, e)
		return
	}
	if !h.bucketExists(a, bucket) {
		if err := h.C.MkdirAll(a.access, bucket); err != nil {
			h.fail(w, r, fromCore(err, errNoSuchBucket))
			return
		}
	}
	// Like us-east-1, creating a bucket one already owns succeeds.
	w.Header().Set("Location", "/"+bucket)
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) bucketExists(a *auth, bucket string) bool {
	fi, err := h.C.Stat(a.access, bucket)
	return err == nil && fi.IsDir
}

// list answers ListObjects (v1) and ListObjectsV2.
func (h *Handler) list(w http.ResponseWriter, r *http.Request, a *auth, bucket string, v2 bool) {
	q := r.URL.Query()
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	maxKeys := 1000
	if v := q.Get("max-keys"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			h.fail(w, r, errInvalidArg)
			return
		}
		maxKeys = min(n, 1000)
	}
	var after string
	if v2 {
		if t := q.Get("continuation-token"); t != "" {
			b, err := base64.RawURLEncoding.DecodeString(t)
			if err != nil {
				h.fail(w, r, newErr(http.StatusBadRequest, "InvalidArgument", "The continuation token provided is incorrect"))
				return
			}
			after = string(b)
		} else {
			after = q.Get("start-after")
		}
	} else {
		after = q.Get("marker")
	}

	// Only the folder that holds everything matching the prefix is read.
	dir := bucket
	if i := strings.LastIndex(prefix, "/"); i > 0 {
		dir = bucket + "/" + prefix[:i]
	}
	from, inclusive := prefix, true
	if after != "" && after >= prefix {
		from, inclusive = after, false
		if delim != "" && strings.HasPrefix(after, prefix) && strings.HasSuffix(after, delim) {
			from = after + "\xff" // continue behind a common prefix
		}
	}

	var contents []objectXML
	var prefixes []prefixXML
	truncated, last, count := false, "", 0
	if _, err := fsname.Clean(dir); err != nil || maxKeys == 0 {
		goto done
	}
scan:
	for {
		batch, err := h.C.ListObjects(a.access, dir, bucket+"/"+from, inclusive, 1000)
		if err != nil {
			break
		}
		for _, o := range batch {
			k := strings.TrimPrefix(o.Path, bucket+"/")
			if !strings.HasPrefix(k, prefix) {
				break scan
			}
			if delim != "" {
				if i := strings.Index(k[len(prefix):], delim); i >= 0 {
					cp := k[:len(prefix)+i+len(delim)]
					if count++; count > maxKeys {
						truncated = true
						break scan
					}
					prefixes = append(prefixes, prefixXML{Prefix: encodeKey(cp, q)})
					last = cp
					from, inclusive = cp+"\xff", false
					continue scan
				}
			}
			if count++; count > maxKeys {
				truncated = true
				break scan
			}
			contents = append(contents, objectXML{Key: encodeKey(k, q), LastModified: isoTime(o.MTime), ETag: quote(o.ETag), Size: o.Size, StorageClass: "STANDARD"})
			last = k
			from, inclusive = k, false
		}
		if len(batch) < 1000 {
			break
		}
	}
done:
	enc := ""
	if q.Get("encoding-type") == "url" {
		enc = "url"
	}
	if v2 {
		res := listV2XML{Name: bucket, Prefix: encodeKey(prefix, q), Delimiter: encodeKey(delim, q), MaxKeys: maxKeys, KeyCount: len(contents) + len(prefixes),
			IsTruncated: truncated, ContinuationToken: q.Get("continuation-token"), StartAfter: encodeKey(q.Get("start-after"), q), EncodingType: enc,
			Contents: contents, CommonPrefixes: prefixes}
		if truncated {
			res.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(last))
		}
		writeXML(w, http.StatusOK, res)
		return
	}
	res := listV1XML{Name: bucket, Prefix: encodeKey(prefix, q), Marker: encodeKey(q.Get("marker"), q), Delimiter: encodeKey(delim, q), MaxKeys: maxKeys,
		IsTruncated: truncated, EncodingType: enc, Contents: contents, CommonPrefixes: prefixes}
	if truncated {
		res.NextMarker = encodeKey(last, q)
	}
	writeXML(w, http.StatusOK, res)
}

// ----- objects -----

func (h *Handler) getObject(w http.ResponseWriter, r *http.Request, a *auth, rel string) {
	o, err := h.C.StatObject(a.access, rel)
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchKey))
		return
	}
	of, err := h.C.Open(a.access, rel, false)
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchKey))
		return
	}
	defer of.File.Close()
	hd := w.Header()
	hd.Set("ETag", quote(o.ETag))
	hd.Set("Accept-Ranges", "bytes")
	hd.Set("Content-Type", "application/octet-stream")
	if o.Mime != "" {
		hd.Set("Content-Type", o.Mime)
	}
	meta := o.MTimeMeta
	if meta == "" {
		meta = formatMTime(of.Info.ModTime())
	}
	hd.Set("X-Amz-Meta-Mtime", meta)
	q := r.URL.Query()
	for param, header := range map[string]string{
		"response-content-type": "Content-Type", "response-content-disposition": "Content-Disposition",
		"response-cache-control": "Cache-Control", "response-content-encoding": "Content-Encoding",
		"response-content-language": "Content-Language", "response-expires": "Expires",
	} {
		if v := q.Get(param); v != "" {
			hd.Set(header, v)
		}
	}
	http.ServeContent(w, r, "", time.UnixMilli(o.MTime), of.File)
}

func (h *Handler) putObject(w http.ResponseWriter, r *http.Request, a *auth, rel string, folder bool) {
	rd, size, e := body(r, a)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	if folder {
		// A "folder/" marker object: create the folder.
		if _, err := io.Copy(io.Discard, rd); err != nil {
			h.fail(w, r, fromCore(err, errInternal))
			return
		}
		if err := h.C.MkdirAll(a.access, rel); err != nil {
			h.fail(w, r, fromCore(err, errNoSuchBucket))
			return
		}
		w.Header().Set("ETag", quote(hex.EncodeToString(md5.New().Sum(nil))))
		w.WriteHeader(http.StatusOK)
		return
	}
	if size < 0 {
		h.fail(w, r, errMissingLength)
		return
	}
	etag, err := h.write(a, rel, rd, size, r.Header.Get("X-Amz-Meta-Mtime"))
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchBucket))
		return
	}
	w.Header().Set("ETag", quote(etag))
	w.WriteHeader(http.StatusOK)
}

// write stores a complete object and returns its MD5 as ETag. meta is its
// modification time as x-amz-meta-mtime ("" for now).
func (h *Handler) write(a *auth, rel string, rd io.Reader, size int64, meta string) (string, error) {
	mtime, meta := parseMTime(meta)
	tmp, idx, err := h.C.TempFor(a.access, rel)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", err
	}
	m, s := md5.New(), sha256.New()
	n, err := io.Copy(f, io.TeeReader(rd, io.MultiWriter(m, s)))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = errIncomplete
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := h.C.PutTempWith(a.access, rel, tmp, idx, core.PutOptions{SHA256: hex.EncodeToString(s.Sum(nil)), MTime: mtime, Via: "s3"}); err != nil {
		return "", err
	}
	etag := hex.EncodeToString(m.Sum(nil))
	h.C.SetETag(a.access, rel, etag, meta)
	return etag, nil
}

func (h *Handler) copyObject(w http.ResponseWriter, r *http.Request, a *auth, rel string) {
	srcRel, e := copySource(r)
	if e != nil {
		h.fail(w, r, e)
		return
	}
	so, err := h.C.StatObject(a.access, srcRel)
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchKey))
		return
	}
	if e := drain(r, a); e != nil {
		h.fail(w, r, e)
		return
	}
	// The copy keeps the time of the source unless new metadata replaces it.
	meta := so.MTimeMeta
	if meta == "" {
		meta = formatMTime(time.UnixMilli(so.MTime))
	}
	if strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		if _, m := parseMTime(r.Header.Get("X-Amz-Meta-Mtime")); m != "" {
			meta = m
		}
	}
	if srcRel == rel {
		// Copying onto itself only updates the metadata (rclone sets times this way).
		mtime, _ := parseMTime(meta)
		if err := h.C.SetMTime(a.access, rel, mtime, meta); err != nil {
			h.fail(w, r, fromCore(err, errNoSuchKey))
			return
		}
	} else {
		of, err := h.C.Open(a.access, srcRel, false)
		if err != nil {
			h.fail(w, r, fromCore(err, errNoSuchKey))
			return
		}
		_, err = h.write(a, rel, of.File, so.Size, meta)
		of.File.Close()
		if err != nil {
			h.fail(w, r, fromCore(err, errNoSuchBucket))
			return
		}
	}
	o, err := h.C.StatObject(a.access, rel)
	if err != nil {
		h.fail(w, r, fromCore(err, errNoSuchKey))
		return
	}
	writeXML(w, http.StatusOK, copyResultXML{LastModified: isoTime(o.MTime), ETag: quote(o.ETag)})
}

// deleteKey removes an object; "folder/" keys remove an empty folder.
func (h *Handler) deleteKey(a *auth, rel string, folder bool) *apiError {
	fi, err := h.C.Stat(a.access, rel)
	if err != nil {
		return nil // deleting what is not there succeeds
	}
	if fi.IsDir != folder {
		return nil
	}
	if folder {
		if objs, _ := h.C.ListObjects(a.access, rel, "", true, 1); len(objs) > 0 {
			return nil
		}
	}
	if err := h.C.Delete(a.access, []string{rel}); err != nil {
		return fromCore(err, nil)
	}
	h.C.SetETag(a.access, rel, "", "")
	return nil
}

func (h *Handler) deleteObjects(w http.ResponseWriter, r *http.Request, a *auth, bucket string) {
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
		Quiet   bool
		Objects []struct{ Key string } `xml:"Object"`
	}
	if err := xml.Unmarshal(data, &req); err != nil || len(req.Objects) > 1000 {
		h.fail(w, r, errMalformedXML)
		return
	}
	res := deleteResultXML{}
	for _, o := range req.Objects {
		rel, ok := objectRel(bucket, o.Key)
		var e *apiError
		if ok {
			e = h.deleteKey(a, rel, strings.HasSuffix(o.Key, "/"))
		}
		if e != nil {
			res.Errors = append(res.Errors, deleteErrorXML{Key: o.Key, Code: e.Code, Message: e.Message})
		} else if !req.Quiet {
			res.Deleted = append(res.Deleted, deletedXML{Key: o.Key})
		}
	}
	writeXML(w, http.StatusOK, res)
}

// ----- helpers -----

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, e *apiError) {
	if e == nil {
		e = errInternal
	}
	if e == errInternal {
		h.Log.Warn("s3 request failed", "method", r.Method, "path", r.URL.Path)
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(e.Status)
		return
	}
	writeXML(w, e.Status, errorXML{Code: e.Code, Message: e.Message, Resource: r.URL.Path, RequestID: w.Header().Get("x-amz-request-id")})
}

// drain reads and checks a body that carries nothing of interest.
func drain(r *http.Request, a *auth) *apiError {
	rd, _, e := body(r, a)
	if e != nil {
		return e
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(rd, 1<<20)); err != nil {
		if ae, ok := err.(*apiError); ok {
			return ae
		}
		return errIncomplete
	}
	return nil
}

func writeXML(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	io.WriteString(w, xml.Header)
	xml.NewEncoder(w).Encode(v)
}

var bucketName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

func validBucket(name string) bool {
	return bucketName.MatchString(name) && !strings.EqualFold(name, "dav") && fsname.ValidName(name)
}

// objectRel turns bucket and key into a path inside the service's folder.
// Keys that the server's file system cannot hold as they are are refused.
func objectRel(bucket, key string) (string, bool) {
	k := strings.TrimSuffix(key, "/")
	if k == "" || strings.HasPrefix(k, "/") || strings.Contains(k, "//") {
		return "", false
	}
	rel := bucket + "/" + k
	if c, err := fsname.Clean(rel); err != nil || c != rel {
		return "", false
	}
	if s, err := fsname.SanitizePath(rel); err != nil || s != rel {
		return "", false
	}
	return rel, true
}

// copySource parses the x-amz-copy-source header ("/bucket/key?versionId=").
func copySource(r *http.Request) (string, *apiError) {
	src := r.Header.Get("X-Amz-Copy-Source")
	if i := strings.Index(src, "?"); i >= 0 {
		src = src[:i]
	}
	src, err := url.PathUnescape(src)
	if err != nil {
		return "", errInvalidArg
	}
	b, k, _ := strings.Cut(strings.TrimPrefix(src, "/"), "/")
	rel, ok := objectRel(b, k)
	if !ok || !validBucket(b) {
		return "", errNoSuchKey
	}
	return rel, nil
}

// unsupported reports sub-resources of a bucket this server does not have.
func unsupported(q url.Values) bool {
	for _, k := range []string{"website", "logging", "notification", "replication", "versions", "requestPayment",
		"accelerate", "analytics", "inventory", "metrics", "intelligent-tiering", "ownershipControls", "publicAccessBlock"} {
		if q.Has(k) {
			return true
		}
	}
	return false
}

func encodeKey(s string, q url.Values) string {
	if q.Get("encoding-type") == "url" {
		return uriEncode(s, false)
	}
	return s
}

func quote(etag string) string { return `"` + etag + `"` }

func isoTime(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

// x-amz-meta-mtime is the modification time as seconds with a fraction
// down to nanoseconds, as rclone writes it.
func formatMTime(t time.Time) string {
	s := strconv.FormatInt(t.Unix(), 10)
	if ns := t.Nanosecond(); ns != 0 {
		s += "." + strings.TrimRight(fmt.Sprintf("%09d", ns), "0")
	}
	return s
}

// parseMTime reads x-amz-meta-mtime exactly (no float rounding) and
// returns it with the value to report back; zero and "" if invalid.
func parseMTime(v string) (time.Time, string) {
	v = strings.TrimSpace(v)
	secs, frac, _ := strings.Cut(v, ".")
	sec, err := strconv.ParseInt(secs, 10, 64)
	if err != nil || sec < 1 || sec > 8e9 || len(frac) > 9 || strings.Trim(frac, "0123456789") != "" {
		return time.Time{}, ""
	}
	ns, _ := strconv.Atoi((frac + "000000000")[:9])
	return time.Unix(sec, int64(ns)), v
}

func requestID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

func owner(a *auth) ownerXML {
	return ownerXML{ID: strings.ToLower(a.key.AccessKey), DisplayName: a.key.Name}
}

// ----- XML documents -----

type errorXML struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string
	Message   string
	Resource  string
	RequestID string `xml:"RequestId"`
}

type ownerXML struct {
	ID          string
	DisplayName string
}

type bucketXML struct {
	Name         string
	CreationDate string
}

type listBucketsXML struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
	Owner   ownerXML
	Buckets []bucketXML `xml:"Buckets>Bucket"`
}

type objectXML struct {
	Key          string
	LastModified string
	ETag         string
	Size         int64
	StorageClass string
}

type prefixXML struct {
	Prefix string
}

type listV2XML struct {
	XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string
	Prefix                string
	Delimiter             string `xml:",omitempty"`
	MaxKeys               int
	KeyCount              int
	IsTruncated           bool
	ContinuationToken     string `xml:",omitempty"`
	NextContinuationToken string `xml:",omitempty"`
	StartAfter            string `xml:",omitempty"`
	EncodingType          string `xml:",omitempty"`
	Contents              []objectXML
	CommonPrefixes        []prefixXML
}

type listV1XML struct {
	XMLName        xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name           string
	Prefix         string
	Marker         string
	NextMarker     string `xml:",omitempty"`
	Delimiter      string `xml:",omitempty"`
	MaxKeys        int
	IsTruncated    bool
	EncodingType   string `xml:",omitempty"`
	Contents       []objectXML
	CommonPrefixes []prefixXML
}

type locationXML struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
}

type versioningXML struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
}

type taggingXML struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Tagging"`
	TagSet  struct{}
}

type aclXML struct {
	XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ AccessControlPolicy"`
	Owner   ownerXML
	Grants  []grantXML `xml:"AccessControlList>Grant"`
}

type grantXML struct {
	Grantee struct {
		XMLNS string `xml:"xmlns:xsi,attr"`
		Type  string `xml:"xsi:type,attr"`
		ID    string
	}
	Permission string
}

func newACL(a *auth) aclXML {
	g := grantXML{Permission: "FULL_CONTROL"}
	if !a.key.CanWrite {
		g.Permission = "READ"
	}
	g.Grantee.XMLNS = "http://www.w3.org/2001/XMLSchema-instance"
	g.Grantee.Type = "CanonicalUser"
	g.Grantee.ID = owner(a).ID
	return aclXML{Owner: owner(a), Grants: []grantXML{g}}
}

type copyResultXML struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
	LastModified string
	ETag         string
}

type deletedXML struct {
	Key string
}

type deleteErrorXML struct {
	Key     string
	Code    string
	Message string
}

type deleteResultXML struct {
	XMLName xml.Name         `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
	Deleted []deletedXML     `xml:"Deleted"`
	Errors  []deleteErrorXML `xml:"Error"`
}
