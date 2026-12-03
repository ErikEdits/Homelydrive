package s3

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/erikedits/homelydrive/internal/server/core"
)

// AWS Signature Version 2, still used by older tools and by boto3 for
// presigned links: https://docs.aws.amazon.com/AmazonS3/latest/userguide/RESTAuthentication.html
// It signs no payload, so uploads are only checked against Content-MD5.

// subresources that belong to the signed resource.
var v2Subresources = map[string]bool{
	"acl": true, "delete": true, "lifecycle": true, "location": true, "logging": true, "notification": true,
	"partNumber": true, "policy": true, "requestPayment": true, "tagging": true, "torrent": true, "uploadId": true,
	"uploads": true, "versionId": true, "versioning": true, "versions": true, "website": true, "cors": true,
	"response-content-type": true, "response-content-language": true, "response-expires": true,
	"response-cache-control": true, "response-content-disposition": true, "response-content-encoding": true,
}

func authenticateV2(r *http.Request, now time.Time, lookup func(accessKey string) (*core.ServiceKey, *core.Access, error)) (*auth, *apiError) {
	q := r.URL.Query()
	var accessKey, signature, date string
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "AWS ") {
		var ok bool
		accessKey, signature, ok = strings.Cut(strings.TrimPrefix(h, "AWS "), ":")
		if !ok {
			return nil, errAuthHeader
		}
		t, err := http.ParseTime(r.Header.Get("Date"))
		if v := r.Header.Get("X-Amz-Date"); v != "" {
			t, err = http.ParseTime(v)
		} else {
			date = r.Header.Get("Date")
		}
		if err != nil {
			return nil, errAuthHeader
		}
		if d := now.Sub(t); d > maxSkew || d < -maxSkew {
			return nil, errSkewed
		}
	} else {
		accessKey, signature, date = q.Get("AWSAccessKeyId"), q.Get("Signature"), q.Get("Expires")
		exp, err := strconv.ParseInt(date, 10, 64)
		if err != nil {
			return nil, errAuthQuery
		}
		if now.Unix() > exp {
			return nil, errExpired
		}
	}
	key, access, err := lookup(accessKey)
	if err != nil {
		return nil, errAccessKey
	}

	var amz []string
	for name, vals := range r.Header {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-amz-") {
			for i, v := range vals {
				vals[i] = strings.TrimSpace(v)
			}
			amz = append(amz, name+":"+strings.Join(vals, ",")+"\n")
		}
	}
	sort.Strings(amz)
	var subs []string
	for k, vals := range q {
		if v2Subresources[k] {
			if vals[0] == "" {
				subs = append(subs, k)
			} else {
				subs = append(subs, k+"="+vals[0])
			}
		}
	}
	sort.Strings(subs)
	resource := ""
	if len(subs) > 0 {
		resource = "?" + strings.Join(subs, "&")
	}
	prefix := r.Method + "\n" + r.Header.Get("Content-Md5") + "\n" + r.Header.Get("Content-Type") + "\n" + date + "\n" + strings.Join(amz, "")
	mac := func(path string) bool {
		m := hmac.New(sha1.New, []byte(key.Secret))
		m.Write([]byte(prefix + path + resource))
		return hmac.Equal([]byte(base64.StdEncoding.EncodeToString(m.Sum(nil))), []byte(signature))
	}
	// Clients differ slightly in how they encode the path.
	if !mac(r.URL.EscapedPath()) && !mac(uriEncode(r.URL.Path, false)) {
		return nil, errSignature
	}
	return &auth{key: key, access: access, payload: unsignedPayload}, nil
}
