package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/erikedits/homelydrive/internal/server/core"
)

// AWS Signature Version 4, the way S3 clients sign their requests:
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-authenticating-requests.html

const (
	algorithm   = "AWS4-HMAC-SHA256"
	timeFormat  = "20060102T150405Z"
	maxSkew     = 15 * time.Minute
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	unsignedPayload        = "UNSIGNED-PAYLOAD"
	streamingSigned        = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrailer = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsigned      = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
)

// auth is a verified request.
type auth struct {
	key    *core.ServiceKey
	access *core.Access
	// For checking the chunks of a streamed upload.
	signingKey []byte
	date       string // X-Amz-Date
	scope      string // 20260101/us-east-1/s3/aws4_request
	signature  string
	payload    string // x-amz-content-sha256
}

// authenticate checks the signature of r. lookup finds the key and the
// folder it may use.
func authenticate(r *http.Request, now time.Time, lookup func(accessKey string) (*core.ServiceKey, *core.Access, error)) (*auth, *apiError) {
	var (
		credential, signedHeaders, signature, date string
		presigned                                  bool
		expires                                    time.Duration
	)
	q := r.URL.Query()
	h := r.Header.Get("Authorization")
	switch {
	case strings.HasPrefix(h, algorithm+" "):
		for _, part := range strings.Split(strings.TrimPrefix(h, algorithm+" "), ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				signedHeaders = v
			case "Signature":
				signature = v
			}
		}
		date = r.Header.Get("X-Amz-Date")
		if date == "" {
			// The Date header in RFC 1123 form is allowed as well.
			if t, err := http.ParseTime(r.Header.Get("Date")); err == nil {
				date = t.UTC().Format(timeFormat)
			}
		}
	case q.Get("X-Amz-Algorithm") == algorithm:
		presigned = true
		credential, signedHeaders, signature, date = q.Get("X-Amz-Credential"), q.Get("X-Amz-SignedHeaders"), q.Get("X-Amz-Signature"), q.Get("X-Amz-Date")
		secs, err := strconv.Atoi(q.Get("X-Amz-Expires"))
		if err != nil || secs <= 0 || secs > 7*24*3600 {
			return nil, errAuthQuery
		}
		expires = time.Duration(secs) * time.Second
	case strings.HasPrefix(h, "AWS "), q.Has("AWSAccessKeyId") && q.Has("Signature"):
		return authenticateV2(r, now, lookup)
	default:
		return nil, errAnonymous
	}
	parts := strings.Split(credential, "/")
	if len(parts) != 5 || parts[4] != "aws4_request" || signature == "" || signedHeaders == "" {
		return nil, errAuthHeader
	}
	t, err := time.Parse(timeFormat, date)
	if err != nil || !strings.HasPrefix(date, parts[1]) {
		return nil, errAuthHeader
	}
	if presigned {
		if now.Before(t.Add(-maxSkew)) {
			return nil, errAuthHeader
		}
		if now.After(t.Add(expires)) {
			return nil, errExpired
		}
	} else if d := now.Sub(t); d > maxSkew || d < -maxSkew {
		return nil, errSkewed
	}

	key, access, err := lookup(parts[0])
	if err != nil {
		return nil, errAccessKey
	}

	payload := unsignedPayload
	if !presigned {
		payload = r.Header.Get("X-Amz-Content-Sha256")
		if payload == "" {
			return nil, errMissingSHA
		}
	}

	scope := strings.Join(parts[1:], "/")
	canonical := strings.Join([]string{
		r.Method,
		uriEncode(r.URL.Path, false),
		canonicalQuery(q, presigned),
		canonicalHeaders(r, signedHeaders),
		signedHeaders,
		payload,
	}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := algorithm + "\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	sk := signingKey(key.Secret, parts[1], parts[2], parts[3])
	if !hmac.Equal([]byte(hex.EncodeToString(hmacSHA256(sk, toSign))), []byte(strings.ToLower(signature))) {
		return nil, errSignature
	}
	return &auth{key: key, access: access, signingKey: sk, date: date, scope: scope, signature: strings.ToLower(signature), payload: payload}, nil
}

func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func canonicalQuery(q url.Values, presigned bool) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		if presigned && k == "X-Amz-Signature" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(uriEncode(k, true))
			b.WriteByte('=')
			b.WriteString(uriEncode(v, true))
		}
	}
	return b.String()
}

func canonicalHeaders(r *http.Request, signed string) string {
	var b strings.Builder
	for _, name := range strings.Split(signed, ";") {
		var v string
		switch name {
		case "host":
			v = r.Host
		case "content-length":
			// net/http moves this header into r.ContentLength.
			v = r.Header.Get("Content-Length")
			if v == "" && r.ContentLength >= 0 {
				v = strconv.FormatInt(r.ContentLength, 10)
			}
		case "transfer-encoding":
			v = strings.Join(r.TransferEncoding, ",")
		default:
			vals := r.Header.Values(name)
			for i, x := range vals {
				vals[i] = strings.Join(strings.Fields(x), " ")
			}
			v = strings.Join(vals, ",")
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(strings.TrimSpace(v))
		b.WriteByte('\n')
	}
	return b.String()
}

// uriEncode encodes like the AWS signers do: everything except letters,
// digits and -._~ (and "/" unless encodeSlash).
func uriEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}
