package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/erikedits/homelydrive/internal/server/core"
)

func awsClient(endpoint string, k *core.ServiceKey, secret string) *awss3.Client {
	return awss3.New(awss3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(k.AccessKey, secret, ""),
	})
}

func apiCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func md5hex(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

// TestS3AWS drives the S3 interface with the official AWS SDK.
func TestS3AWS(t *testing.T) {
	e, srv := servicesEnv(t)
	ctx := context.Background()
	k, _ := e.core.CreateServiceKey("Proxmox", true)
	c := awsClient(srv.URL, k, k.Secret)

	if _, err := c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("backups")}); err != nil {
		t.Fatal("create bucket:", err)
	}
	lb, err := c.ListBuckets(ctx, &awss3.ListBucketsInput{})
	if err != nil || len(lb.Buckets) != 1 || *lb.Buckets[0].Name != "backups" {
		t.Fatalf("list buckets: %v %+v", err, lb)
	}

	data := []byte("vzdump archive 0123456789")
	put, err := c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("backups"), Key: aws.String("dump/vm-100.vma.zst"),
		Body: bytes.NewReader(data), Metadata: map[string]string{"mtime": "1700000000.5"}})
	if err != nil {
		t.Fatal("put:", err)
	}
	if strings.Trim(*put.ETag, `"`) != md5hex(data) {
		t.Fatalf("etag %s, want md5 %s", *put.ETag, md5hex(data))
	}
	head, err := c.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("backups"), Key: aws.String("dump/vm-100.vma.zst")})
	if err != nil || *head.ContentLength != int64(len(data)) || head.LastModified.Unix() != 1700000000 || head.Metadata["mtime"] != "1700000000.5" {
		t.Fatalf("head: %v %+v", err, head)
	}
	got, err := c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("backups"), Key: aws.String("dump/vm-100.vma.zst"), Range: aws.String("bytes=7-13")})
	if err != nil {
		t.Fatal("get range:", err)
	}
	part, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if string(part) != "archive" {
		t.Fatalf("range %q", part)
	}
	if _, err := c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("backups"), Key: aws.String("fehlt")}); apiCode(err) != "NoSuchKey" {
		t.Fatalf("missing key: %v", err)
	}

	// The object is a normal file in the service's folder.
	space, _ := e.core.ServicesSpace()
	admin, _ := e.core.GetUserByName("admin")
	a, _ := e.core.ResolveAccess(admin, "team:"+itoa(int(space.ID)))
	if fi, err := e.core.Stat(a, "Proxmox/backups/dump/vm-100.vma.zst"); err != nil || fi.Size != int64(len(data)) {
		t.Fatalf("not a file in Homelydrive: %+v %v", fi, err)
	}

	// Listing with prefix, delimiter and pages.
	for i := 1; i <= 5; i++ {
		c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("backups"), Key: aws.String("logs/" + string(rune('a'+i)) + ".log"), Body: strings.NewReader("x")})
	}
	c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("backups"), Key: aws.String("readme.txt"), Body: strings.NewReader("hi")})
	top, err := c.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String("backups"), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatal(err)
	}
	var prefixes, keys []string
	for _, p := range top.CommonPrefixes {
		prefixes = append(prefixes, *p.Prefix)
	}
	for _, o := range top.Contents {
		keys = append(keys, *o.Key)
	}
	if strings.Join(prefixes, ",") != "dump/,logs/" || strings.Join(keys, ",") != "readme.txt" {
		t.Fatalf("top level: %v %v", prefixes, keys)
	}
	var all []string
	pages := awss3.NewListObjectsV2Paginator(c, &awss3.ListObjectsV2Input{Bucket: aws.String("backups"), Prefix: aws.String("logs/"), MaxKeys: aws.Int32(2)})
	n := 0
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n++
		for _, o := range p.Contents {
			all = append(all, *o.Key)
		}
	}
	if len(all) != 5 || n != 3 || !sort.StringsAreSorted(all) {
		t.Fatalf("pages %d: %v", n, all)
	}

	// Copy, server-side.
	if _, err := c.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("backups"), Key: aws.String("copy.txt"), CopySource: aws.String("backups/readme.txt")}); err != nil {
		t.Fatal("copy:", err)
	}

	// Big files go in parts.
	big := bytes.Repeat([]byte("0123456789abcdef"), 12<<20/16)
	up := manager.NewUploader(c, func(u *manager.Uploader) { u.PartSize = 5 << 20 })
	res, err := up.Upload(ctx, &awss3.PutObjectInput{Bucket: aws.String("backups"), Key: aws.String("big/disk.img"), Body: bytes.NewReader(big)})
	if err != nil {
		t.Fatal("multipart:", err)
	}
	if !strings.HasSuffix(strings.Trim(*res.ETag, `"`), "-3") {
		t.Fatalf("multipart etag %s", *res.ETag)
	}
	got, err = c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("backups"), Key: aws.String("big/disk.img")})
	if err != nil {
		t.Fatal(err)
	}
	back, _ := io.ReadAll(got.Body)
	got.Body.Close()
	if !bytes.Equal(back, big) {
		t.Fatalf("multipart content differs: %d bytes", len(back))
	}

	// Presigned links work without the SDK.
	ps := awss3.NewPresignClient(c)
	link, err := ps.PresignGetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("backups"), Key: aws.String("readme.txt")}, awss3.WithPresignExpires(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hi" {
		t.Fatalf("presigned: %d %s", resp.StatusCode, body)
	}
	u, _ := url.Parse(link.URL)
	q := u.Query()
	q.Set("X-Amz-Signature", strings.Repeat("0", 64))
	u.RawQuery = q.Encode()
	if resp, _ := http.Get(u.String()); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forged link: %d", resp.StatusCode)
	}

	// Deleting.
	if _, err := c.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String("backups")}); apiCode(err) != "BucketNotEmpty" {
		t.Fatalf("delete non-empty bucket: %v", err)
	}
	del, err := c.DeleteObjects(ctx, &awss3.DeleteObjectsInput{Bucket: aws.String("backups"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("copy.txt")}, {Key: aws.String("readme.txt")}, {Key: aws.String("gibt-es-nicht")},
	}}})
	if err != nil || len(del.Deleted) != 3 || len(del.Errors) != 0 {
		t.Fatalf("delete objects: %v %+v", err, del)
	}
	if _, err := c.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("backups"), Key: aws.String("readme.txt")}); err == nil {
		t.Fatal("deleted object still there")
	}

	// Wrong secret and read-only keys.
	if _, err := awsClient(srv.URL, k, "falsch").ListBuckets(ctx, &awss3.ListBucketsInput{}); apiCode(err) != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret: %v", err)
	}
	ro, _ := e.core.CreateServiceKey("Nur-Lesen", false)
	rc := awsClient(srv.URL, ro, ro.Secret)
	rc.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("x")})
	if _, err := rc.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("x"), Key: aws.String("y"), Body: strings.NewReader("z")}); apiCode(err) != "AccessDenied" && apiCode(err) != "NoSuchBucket" {
		t.Fatalf("read-only put: %v", err)
	}
}

// TestS3AWSOverHTTPS: over HTTPS (e.g. through a Cloudflare tunnel) the
// AWS SDK streams unsigned chunks with a checksum in the trailer.
func TestS3AWSOverHTTPS(t *testing.T) {
	e, _ := servicesEnv(t)
	ctx := context.Background()
	srv := httptest.NewTLSServer(e.api.ServicesHandler())
	t.Cleanup(srv.Close)
	k, _ := e.core.CreateServiceKey("Bot", true)
	c := awss3.New(awss3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, HTTPClient: srv.Client(),
		Credentials: credentials.NewStaticCredentialsProvider(k.AccessKey, k.Secret, ""),
	})
	if _, err := c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("b")}); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("abc"), 70000)
	for _, algo := range []types.ChecksumAlgorithm{"", types.ChecksumAlgorithmCrc32, types.ChecksumAlgorithmCrc32c, types.ChecksumAlgorithmSha256, types.ChecksumAlgorithmCrc64nvme} {
		key := "f-" + string(algo)
		// A reader without Seek makes the SDK stream the body.
		_, err := c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String(key), Body: io.NopCloser(bytes.NewReader(data)),
			ContentLength: aws.Int64(int64(len(data))), ChecksumAlgorithm: algo})
		if err != nil {
			t.Fatalf("put %s: %v", algo, err)
		}
		got, err := c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		back, _ := io.ReadAll(got.Body)
		got.Body.Close()
		if !bytes.Equal(back, data) {
			t.Fatalf("%s: content differs", algo)
		}
	}
}

// TestS3Minio uses minio-go (as restic does), which signs every chunk of an
// upload over plain HTTP.
func TestS3Minio(t *testing.T) {
	e, srv := servicesEnv(t)
	ctx := context.Background()
	k, _ := e.core.CreateServiceKey("restic", true)
	host := strings.TrimPrefix(srv.URL, "http://")
	mc, err := minio.New(host, &minio.Options{Creds: miniocreds.NewStaticV4(k.AccessKey, k.Secret, ""), BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := mc.MakeBucket(ctx, "repo", minio.MakeBucketOptions{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := mc.BucketExists(ctx, "repo"); !ok || err != nil {
		t.Fatalf("exists: %v %v", ok, err)
	}
	data := bytes.Repeat([]byte("restic pack "), 100000)
	if _, err := mc.PutObject(ctx, "repo", "data/ab/abcdef", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
		t.Fatal("streaming put:", err)
	}
	// With a checksum in the trailer.
	tc, _ := minio.New(host, &minio.Options{Creds: miniocreds.NewStaticV4(k.AccessKey, k.Secret, ""), BucketLookup: minio.BucketLookupPath, TrailingHeaders: true})
	if _, err := tc.PutObject(ctx, "repo", "data/cd/cdef", bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{Checksum: minio.ChecksumCRC32C}); err != nil {
		t.Fatal("put with checksum:", err)
	}
	// In parts.
	big := bytes.Repeat([]byte("x"), 11<<20)
	if _, err := mc.PutObject(ctx, "repo", "snapshots/big", bytes.NewReader(big), int64(len(big)), minio.PutObjectOptions{PartSize: 5 << 20}); err != nil {
		t.Fatal("multipart:", err)
	}
	var keys []string
	for o := range mc.ListObjects(ctx, "repo", minio.ListObjectsOptions{Recursive: true}) {
		if o.Err != nil {
			t.Fatal(o.Err)
		}
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, ",") != "data/ab/abcdef,data/cd/cdef,snapshots/big" {
		t.Fatalf("keys %v", keys)
	}
	obj, err := mc.GetObject(ctx, "repo", "snapshots/big", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	back, err := io.ReadAll(obj)
	if err != nil || !bytes.Equal(back, big) {
		t.Fatalf("get big: %v %d", err, len(back))
	}
	if err := mc.RemoveObject(ctx, "repo", "data/ab/abcdef", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	// A tampered chunk is refused.
	bad, _ := minio.New(host, &minio.Options{Creds: miniocreds.NewStaticV4(k.AccessKey, "falsch", ""), BucketLookup: minio.BucketLookupPath})
	if _, err := bad.PutObject(ctx, "repo", "evil", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err == nil {
		t.Fatal("wrong secret accepted")
	}
}

// TestS3SigV2 checks the old signature, which boto3 still uses for links.
func TestS3SigV2(t *testing.T) {
	e, srv := servicesEnv(t)
	k, _ := e.core.CreateServiceKey("Alt", true)
	sign := func(s string) string {
		m := hmac.New(sha1.New, []byte(k.Secret))
		m.Write([]byte(s))
		return base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	// Header signature: create bucket and upload.
	do := func(method, p, body, contentType string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+p, strings.NewReader(body))
		date := time.Now().UTC().Format(http.TimeFormat)
		req.Header.Set("Date", date)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Authorization", "AWS "+k.AccessKey+":"+sign(method+"\n\n"+contentType+"\n"+date+"\n"+p))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := do("PUT", "/alt", "", ""); resp.StatusCode != 200 {
		t.Fatalf("create bucket: %d", resp.StatusCode)
	}
	if resp := do("PUT", "/alt/Datei%20mit%20Leerzeichen.txt", "hallo", "text/plain"); resp.StatusCode != 200 {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	// Presigned link.
	exp := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	p := "/alt/Datei%20mit%20Leerzeichen.txt"
	link := srv.URL + p + "?AWSAccessKeyId=" + k.AccessKey + "&Expires=" + exp + "&Signature=" + url.QueryEscape(sign("GET\n\n\n"+exp+"\n"+p))
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hallo" {
		t.Fatalf("presigned v2: %d %s", resp.StatusCode, body)
	}
	if resp, _ := http.Get(strings.Replace(link, "Expires="+exp, "Expires=1", 1)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired link: %d", resp.StatusCode)
	}
}
