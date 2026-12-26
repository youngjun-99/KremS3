package gateway

import (
	"encoding/xml"
	"errors"
	"net/http"

	"github.com/youngjun-99/krems3/internal/sigv4"
)

// apiError is an S3 error response.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func errorf(status int, code, msg string) *apiError {
	return &apiError{Status: status, Code: code, Message: msg}
}

var (
	errNoSuchBucket   = errorf(404, "NoSuchBucket", "The specified bucket does not exist")
	errNoSuchKey      = errorf(404, "NoSuchKey", "The specified key does not exist.")
	errNotImplemented = errorf(501, "NotImplemented", "A header or query you provided implies functionality that is not implemented")
	errMethod         = errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
	errSlowDown       = errorf(503, "SlowDown", "The backend's monthly request allowance is exhausted. Please reduce your request rate.")
	errNoStorage      = errorf(507, "InsufficientStorage", "No backend has room for this object.")
	errInternal       = errorf(500, "InternalError", "We encountered an internal error. Please try again.")
	errMissingLength  = errorf(411, "MissingContentLength", "You must provide the Content-Length HTTP header.")
	errTooLarge       = errorf(400, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed size")
	errKeyTooLong     = errorf(400, "KeyTooLongError", "Your key is too long")
	errBadDigest      = errorf(400, "BadDigest", "The Content-MD5 or checksum you specified did not match what we received.")
	errSHAMismatch    = errorf(400, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
	errIncomplete     = errorf(400, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header.")
	errPrecondition   = errorf(412, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	errInvalidRange   = errorf(416, "InvalidRange", "The requested range is not satisfiable")
	errMalformedXML   = errorf(400, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
	errMetaTooLarge   = errorf(400, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size.")
)

var authStatus = map[string]int{
	"AccessDenied":                      403,
	"SignatureDoesNotMatch":             403,
	"InvalidAccessKeyId":                403,
	"RequestTimeTooSkewed":              403,
	"AuthorizationHeaderMalformed":      400,
	"AuthorizationQueryParametersError": 400,
	"InvalidRequest":                    400,
	"InvalidArgument":                   400,
	"IncompleteBody":                    400,
	"InvalidChunkSizeError":             400,
	"MalformedTrailerError":             400,
}

// toAPIError maps any error from request handling to an S3 error.
func toAPIError(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	var se *sigv4.Error
	if errors.As(err, &se) {
		st, ok := authStatus[se.Code]
		if !ok {
			st = 400
		}
		return errorf(st, se.Code, se.Message)
	}
	return errInternal
}

type xmlError struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Resource  string   `xml:"Resource,omitempty"`
	RequestID string   `xml:"RequestId"`
}

func writeError(w http.ResponseWriter, r *http.Request, e *apiError) {
	if r.Method == http.MethodHead {
		w.WriteHeader(e.Status)
		return
	}
	writeXML(w, e.Status, xmlError{
		Code: e.Code, Message: e.Message, Resource: r.URL.Path,
		RequestID: w.Header().Get("X-Amz-Request-Id"),
	})
}

const xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"

func writeXML(w http.ResponseWriter, status int, v any) {
	out, err := xml.Marshal(v)
	if err != nil {
		status, out = 500, []byte("<Error><Code>InternalError</Code></Error>")
	}
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	w.Write([]byte(xml.Header))
	w.Write(out)
}
