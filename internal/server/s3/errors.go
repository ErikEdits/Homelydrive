package s3

import (
	"errors"
	"net/http"

	"github.com/erikedits/homelydrive/internal/server/core"
)

// apiError is an S3 error response.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func newErr(status int, code, msg string) *apiError { return &apiError{status, code, msg} }

var (
	errAnonymous      = newErr(http.StatusForbidden, "AccessDenied", "Anonymous access is not allowed. Use the access key of a service.")
	errAccessDenied   = newErr(http.StatusForbidden, "AccessDenied", "Access Denied")
	errAccessKey      = newErr(http.StatusForbidden, "InvalidAccessKeyId", "The access key does not exist.")
	errSignature      = newErr(http.StatusForbidden, "SignatureDoesNotMatch", "The request signature does not match. Check the secret key.")
	errSkewed         = newErr(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.")
	errExpired        = newErr(http.StatusForbidden, "AccessDenied", "Request has expired")
	errSigV2          = newErr(http.StatusBadRequest, "InvalidRequest", "Only AWS Signature Version 4 is supported.")
	errAuthHeader     = newErr(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed.")
	errAuthQuery      = newErr(http.StatusBadRequest, "AuthorizationQueryParametersError", "The presigned URL is malformed.")
	errMissingSHA     = newErr(http.StatusBadRequest, "InvalidRequest", "Missing or invalid x-amz-content-sha256 header.")
	errSHA256Mismatch = newErr(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided x-amz-content-sha256 does not match the payload.")
	errBadDigest      = newErr(http.StatusBadRequest, "BadDigest", "The checksum of the payload does not match.")
	errInvalidDigest  = newErr(http.StatusBadRequest, "InvalidDigest", "The checksum header is invalid.")
	errChecksumAlgo   = newErr(http.StatusBadRequest, "InvalidRequest", "Unsupported checksum algorithm.")
	errMissingLength  = newErr(http.StatusLengthRequired, "MissingContentLength", "You must provide the Content-Length HTTP header.")
	errIncomplete     = newErr(http.StatusBadRequest, "IncompleteBody", "The request body is incomplete or malformed.")
	errNoSuchBucket   = newErr(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.")
	errNoSuchKey      = newErr(http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
	errNoSuchUpload   = newErr(http.StatusNotFound, "NoSuchUpload", "The specified multipart upload does not exist.")
	errBucketNotEmpty = newErr(http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty.")
	errBucketName     = newErr(http.StatusBadRequest, "InvalidBucketName", "The specified bucket is not valid.")
	errKeyName        = newErr(http.StatusBadRequest, "InvalidArgument", "This object name cannot be stored on the server (unsupported characters or path).")
	errInvalidPart    = newErr(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found.")
	errPartOrder      = newErr(http.StatusBadRequest, "InvalidPartOrder", "The list of parts was not in ascending order.")
	errMalformedXML   = newErr(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed.")
	errInvalidArg     = newErr(http.StatusBadRequest, "InvalidArgument", "Invalid argument.")
	errNotImplemented = newErr(http.StatusNotImplemented, "NotImplemented", "This operation is not supported by Homelydrive.")
	errMethod         = newErr(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	errSlowDown       = newErr(http.StatusServiceUnavailable, "SlowDown", "Too many failed sign-ins, please wait.")
	errInternal       = newErr(http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.")
)

// fromCore maps an error of the core to an S3 error; notFound is used for
// core.ErrNotFound (NoSuchKey or NoSuchBucket).
func fromCore(err error, notFound *apiError) *apiError {
	var ae *apiError
	var br *core.BadRequest
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ae):
		return ae
	case errors.Is(err, core.ErrNotFound):
		return notFound
	case errors.Is(err, core.ErrForbidden):
		return errAccessDenied
	case errors.Is(err, core.ErrExists):
		return newErr(http.StatusConflict, "InvalidRequest", "A folder or file with this name is in the way.")
	case errors.Is(err, core.ErrQuota):
		return newErr(http.StatusForbidden, "QuotaExceeded", "The storage limit is reached.")
	case errors.As(err, &br):
		return newErr(http.StatusBadRequest, "InvalidArgument", br.Msg)
	}
	return errInternal
}
