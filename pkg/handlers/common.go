package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"log/slog"
	"net/http"
)

const serverHeader = "NativeS3-Bridge"

type S3Error struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	Resource  string   `xml:"Resource"`
	RequestID string   `xml:"RequestId"`
}

func WriteS3Error(w http.ResponseWriter, code string, httpStatus int, resource string) {
	WriteS3ErrorWithMessage(w, code, httpStatus, resource, errorMessage(code))
}

// WriteS3ErrorWithMessage writes a standard S3 XML error with a caller
// supplied message (used when a generic code such as InvalidRequest or
// NotImplemented needs to explain exactly which feature was rejected).
func WriteS3ErrorWithMessage(w http.ResponseWriter, code string, httpStatus int, resource, message string) {
	requestID := ensureStandardHeaders(w)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(httpStatus)
	if err := xml.NewEncoder(w).Encode(S3Error{
		Code:      code,
		Message:   message,
		Resource:  resource,
		RequestID: requestID,
	}); err != nil {
		slog.Warn("write s3 error", "error", err)
	}
}

// s3HeaderError is a request header validation failure that already knows the
// S3 error code and human readable message to return.
type s3HeaderError struct {
	code    string
	message string
	status  int
}

func (e *s3HeaderError) Error() string { return e.message }

func newInvalidRequestError(message string) error {
	return &s3HeaderError{code: "InvalidRequest", message: message, status: http.StatusBadRequest}
}

func newNotImplementedError(message string) error {
	return &s3HeaderError{code: "NotImplemented", message: message, status: http.StatusNotImplemented}
}

func WriteXML(w http.ResponseWriter, status int, v any) {
	ensureStandardHeaders(w)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(xml.Header))
	if err := xml.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write xml response", "error", err)
	}
}

func SetStandardHeaders(w http.ResponseWriter) {
	ensureStandardHeaders(w)
}

func ensureStandardHeaders(w http.ResponseWriter) string {
	requestID := w.Header().Get("x-amz-request-id")
	if requestID == "" {
		requestID = randomRequestID()
		w.Header().Set("x-amz-request-id", requestID)
	}
	w.Header().Set("Server", serverHeader)
	return requestID
}

func randomRequestID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "0000000000000000"
	}
	return hex.EncodeToString(buf)
}

func errorMessage(code string) string {
	switch code {
	case "NoSuchKey":
		return "The specified key does not exist."
	case "NoSuchBucket":
		return "The specified bucket does not exist."
	case "InvalidArgument":
		return "Invalid argument."
	case "InvalidBucketName":
		return "The specified bucket is not valid."
	case "InvalidRange":
		return "The requested range is not satisfiable."
	case "BadDigest":
		return "The Content-MD5 or checksum value you specified did not match what we received."
	case "InvalidDigest":
		return "The Content-MD5 or checksum value you specified was invalid."
	case "MethodNotAllowed":
		return "The specified method is not allowed."
	case "AccessDenied":
		return "Access denied."
	case "InvalidAccessKeyId":
		return "The AWS access key ID you provided does not exist in our records."
	case "SignatureDoesNotMatch":
		return "The request signature we calculated does not match the signature you provided."
	case "RequestTimeTooSkewed":
		return "The difference between the request time and the server time is too large."
	case "QuotaExceeded":
		return "The requested object exceeds the credential quota."
	case "SlowDown":
		return "Please reduce your request rate."
	case "BucketNotEmpty":
		return "The bucket you tried to delete is not empty."
	case "MalformedXML":
		return "The XML you provided was not well-formed or did not validate."
	case "InvalidRequest":
		return "The request is not valid."
	case "PreconditionFailed":
		return "At least one of the pre-conditions you specified did not hold."
	case "NotImplemented":
		return "A header you provided implies functionality that is not implemented."
	case "NoSuchUpload":
		return "The specified multipart upload does not exist."
	case "InvalidPart":
		return "One or more of the specified parts could not be found or had an invalid ETag."
	case "InvalidPartOrder":
		return "The list of parts was not in ascending order."
	case "IncompleteBody":
		return "The request body terminated unexpectedly, or the provided content length does not match the decoded length."
	default:
		return "Internal server error."
	}
}
