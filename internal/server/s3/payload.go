package s3

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// body returns the payload of a request with all its checks applied: the
// signed SHA-256, the signatures of streamed chunks, Content-MD5 and the
// x-amz-checksum-* values. A failed check surfaces as an *apiError from Read
// at the end of the stream. size is the decoded length (-1 if unknown).
func body(r *http.Request, a *auth) (io.Reader, int64, *apiError) {
	var rd io.Reader = r.Body
	size := r.ContentLength
	trailer := ""
	switch a.payload {
	case unsignedPayload:
	case streamingSigned, streamingSignedTrailer, streamingUnsigned:
		n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || n < 0 {
			return nil, 0, errMissingLength
		}
		size = n
		if a.payload != streamingSigned {
			trailer = strings.ToLower(strings.TrimSpace(r.Header.Get("X-Amz-Trailer")))
		}
		cr := &chunkReader{r: bufio.NewReaderSize(r.Body, 64<<10), a: a, signed: a.payload != streamingUnsigned, prev: a.signature, trailer: trailer}
		if trailer != "" {
			cr.sum = checksumHash(strings.TrimPrefix(trailer, "x-amz-checksum-"))
			if cr.sum == nil {
				return nil, 0, errChecksumAlgo
			}
		}
		rd = &lengthReader{r: cr, want: n}
	default:
		if len(a.payload) != 64 {
			return nil, 0, errMissingSHA
		}
		rd = &verifyReader{r: rd, h: sha256.New(), want: strings.ToLower(a.payload), hexOut: true, err: errSHA256Mismatch}
	}
	if v := r.Header.Get("Content-Md5"); v != "" {
		want, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(want) != md5.Size {
			return nil, 0, errInvalidDigest
		}
		rd = &verifyReader{r: rd, h: md5.New(), want: string(want), err: errBadDigest}
	}
	for _, algo := range []string{"crc32", "crc32c", "crc64nvme", "sha1", "sha256"} {
		v := r.Header.Get("X-Amz-Checksum-" + algo)
		if v == "" || trailer == "x-amz-checksum-"+algo {
			continue
		}
		want, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, 0, errInvalidDigest
		}
		rd = &verifyReader{r: rd, h: checksumHash(algo), want: string(want), err: errBadDigest}
	}
	return rd, size, nil
}

// verifyReader compares a hash of everything read with want at EOF.
type verifyReader struct {
	r      io.Reader
	h      hash.Hash
	want   string
	hexOut bool
	err    *apiError
}

func (v *verifyReader) Read(p []byte) (int, error) {
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	if err == io.EOF {
		got := string(v.h.Sum(nil))
		if v.hexOut {
			got = hex.EncodeToString([]byte(got))
		}
		if got != v.want {
			return n, v.err
		}
	}
	return n, err
}

// lengthReader fails if the stream ends before or after want bytes.
type lengthReader struct {
	r    io.Reader
	want int64
	n    int64
}

func (l *lengthReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.want || (err == io.EOF && l.n != l.want) {
		return n, errIncomplete
	}
	return n, err
}

// chunkReader decodes the aws-chunked body of a streamed upload:
//
//	<hex size>;chunk-signature=<signature>\r\n<data>\r\n ... 0;chunk-signature=<signature>\r\n
//	[x-amz-checksum-crc32:<base64>\r\n[x-amz-trailer-signature:<signature>\r\n]]\r\n
//
// Unsigned uploads leave out the ";chunk-signature=..." parts.
type chunkReader struct {
	r       *bufio.Reader
	a       *auth
	signed  bool
	prev    string // signature of the previous chunk, starting with the request's
	trailer string // name of the trailing checksum header, if any
	sum     hash.Hash

	left    int64     // bytes left in the current chunk
	sig     string    // signature of the current chunk
	h       hash.Hash // SHA-256 of the current chunk
	started bool
	done    bool
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	for c.left == 0 {
		if c.started {
			if err := c.endChunk(); err != nil {
				return 0, err
			}
		}
		last, err := c.nextChunk()
		if err != nil {
			return 0, err
		}
		if last {
			c.done = true
			return 0, io.EOF
		}
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.h != nil {
		c.h.Write(p[:n])
	}
	if c.sum != nil {
		c.sum.Write(p[:n])
	}
	if err == io.EOF {
		err = errIncomplete
	}
	return n, err
}

// nextChunk reads a chunk header; for the final chunk also the trailer.
func (c *chunkReader) nextChunk() (last bool, err error) {
	line, err := c.line()
	if err != nil {
		return false, err
	}
	sizeHex, ext, _ := strings.Cut(line, ";")
	size, perr := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
	if perr != nil || size < 0 {
		return false, errIncomplete
	}
	c.sig = ""
	if c.signed {
		k, v, _ := strings.Cut(strings.TrimSpace(ext), "=")
		if k != "chunk-signature" || v == "" {
			return false, errSignature
		}
		c.sig = strings.ToLower(v)
		c.h = sha256.New()
	}
	c.started = true
	c.left = size
	if size > 0 {
		return false, nil
	}
	if err := c.checkSignature(); err != nil {
		return true, err
	}
	return true, c.readTrailer()
}

// endChunk consumes the CRLF after a chunk and checks its signature.
func (c *chunkReader) endChunk() error {
	if line, err := c.line(); err != nil || line != "" {
		return errIncomplete
	}
	return c.checkSignature()
}

func (c *chunkReader) checkSignature() error {
	if !c.signed {
		return nil
	}
	sum := emptySHA256
	if c.h != nil {
		sum = hex.EncodeToString(c.h.Sum(nil))
	}
	toSign := "AWS4-HMAC-SHA256-PAYLOAD\n" + c.a.date + "\n" + c.a.scope + "\n" + c.prev + "\n" + emptySHA256 + "\n" + sum
	want := hex.EncodeToString(hmacSHA256(c.a.signingKey, toSign))
	if !hmac.Equal([]byte(want), []byte(c.sig)) {
		return errSignature
	}
	c.prev = c.sig
	c.h = nil
	return nil
}

func (c *chunkReader) readTrailer() error {
	headers := map[string]string{}
	var canonical strings.Builder
	trailerSig := ""
	for {
		line, err := c.line()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if line == "" {
			// Some clients put an empty line between the checksum and its
			// signature (minio-go), AWS does not.
			if c.signed && c.trailer != "" && trailerSig == "" && len(headers) > 0 {
				continue
			}
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return errIncomplete
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k == "x-amz-trailer-signature" {
			trailerSig = strings.ToLower(v)
			continue
		}
		headers[k] = v
		canonical.WriteString(k + ":" + v + "\n")
	}
	if c.signed && c.trailer != "" {
		sum := sha256.Sum256([]byte(canonical.String()))
		toSign := "AWS4-HMAC-SHA256-TRAILER\n" + c.a.date + "\n" + c.a.scope + "\n" + c.prev + "\n" + hex.EncodeToString(sum[:])
		if !hmac.Equal([]byte(hex.EncodeToString(hmacSHA256(c.a.signingKey, toSign))), []byte(trailerSig)) {
			return errSignature
		}
	}
	if c.trailer != "" {
		want, err := base64.StdEncoding.DecodeString(headers[c.trailer])
		if err != nil || len(want) == 0 {
			return errInvalidDigest
		}
		if !bytes.Equal(want, c.sum.Sum(nil)) {
			return errBadDigest
		}
	}
	return nil
}

// line reads up to "\n" and drops a trailing "\r".
func (c *chunkReader) line() (string, error) {
	s, err := c.r.ReadString('\n')
	if err != nil {
		if err == io.EOF && s == "" {
			return "", io.EOF
		}
		if err == io.EOF {
			return "", errIncomplete
		}
		return "", err
	}
	if len(s) > 4096 {
		return "", errIncomplete
	}
	return strings.TrimRight(s, "\r\n"), nil
}

// checksumHash returns the hash for an x-amz-checksum-* algorithm.
func checksumHash(algo string) hash.Hash {
	switch strings.ToLower(algo) {
	case "crc32":
		return crc32.NewIEEE()
	case "crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "crc64nvme":
		return &crc64Hash{table: crc64NVME}
	case "sha1":
		return sha1.New()
	case "sha256":
		return sha256.New()
	}
	return nil
}

// CRC-64/NVME, the default checksum of newer AWS SDKs. hash/crc64 has the
// table but no hash.Hash with a big-endian sum, so wrap it.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

type crc64Hash struct {
	table *crc64.Table
	crc   uint64
}

func (h *crc64Hash) Write(p []byte) (int, error) {
	h.crc = crc64.Update(h.crc, h.table, p)
	return len(p), nil
}
func (h *crc64Hash) Sum(b []byte) []byte { return binary.BigEndian.AppendUint64(b, h.crc) }
func (h *crc64Hash) Reset()              { h.crc = 0 }
func (h *crc64Hash) Size() int           { return 8 }
func (h *crc64Hash) BlockSize() int      { return 1 }
