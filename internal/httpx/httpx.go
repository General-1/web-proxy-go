// Package httpx holds the HTTP helpers shared by the warehouse node, the
// proxy and the command-line tools: content negotiation (XML or JSON),
// decoding request/response bodies and error replies.
package httpx

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// MaxBodyBytes bounds a request body.
const MaxBodyBytes = 1 << 20

// Format is a representation the system can produce or accept.
type Format string

const (
	JSON Format = "json"
	XML  Format = "xml"
)

// ContentType is the media type sent for this format.
func (f Format) ContentType() string {
	if f == XML {
		return "application/xml; charset=utf-8"
	}
	return "application/json; charset=utf-8"
}

// MediaType is the bare media type, as used in an Accept header.
func (f Format) MediaType() string {
	if f == XML {
		return "application/xml"
	}
	return "application/json"
}

// ParseFormat turns "json"/"xml" (command-line flags) into a Format.
func ParseFormat(s string) (Format, error) {
	switch strings.ToLower(s) {
	case "json":
		return JSON, nil
	case "xml":
		return XML, nil
	}
	return "", fmt.Errorf("unknown format %q (use json or xml)", s)
}

// Negotiate chooses the response format from the Accept header.
//
// No Accept header means JSON. Each listed media type may carry a quality
// value (q=0..1); the highest q wins, and on a tie a concrete type
// (application/xml) beats a wildcard (*/*). ok is false when the client
// accepts neither JSON nor XML: the server must answer 406 Not Acceptable.
func Negotiate(accept string) (f Format, ok bool) {
	if strings.TrimSpace(accept) == "" {
		return JSON, true
	}
	bestQ, bestConcrete := 0.0, false
	for part := range strings.SplitSeq(accept, ",") {
		mediaType, q := parseAcceptPart(part)
		var cand Format
		concrete := true
		switch mediaType {
		case "application/json":
			cand = JSON
		case "application/xml", "text/xml":
			cand = XML
		case "*/*", "application/*":
			cand, concrete = JSON, false
		default:
			continue
		}
		if q <= 0 {
			continue
		}
		if q > bestQ || (q == bestQ && concrete && !bestConcrete) {
			f, bestQ, bestConcrete = cand, q, concrete
		}
	}
	return f, bestQ > 0
}

func parseAcceptPart(part string) (mediaType string, q float64) {
	fields := strings.Split(part, ";")
	mediaType = strings.ToLower(strings.TrimSpace(fields[0]))
	q = 1
	for _, p := range fields[1:] {
		k, v, found := strings.Cut(strings.TrimSpace(p), "=")
		if !found || strings.TrimSpace(strings.ToLower(k)) != "q" {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || parsed < 0 || parsed > 1 {
			return mediaType, 0
		}
		q = parsed
	}
	return mediaType, q
}

// FormatOfContentType maps a Content-Type header to a Format.
func FormatOfContentType(ct string) (Format, error) {
	if strings.TrimSpace(ct) == "" {
		return "", errors.New("Content-Type header is required (application/json or application/xml)")
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "", fmt.Errorf("invalid Content-Type %q", ct)
	}
	switch mt {
	case "application/json":
		return JSON, nil
	case "application/xml", "text/xml":
		return XML, nil
	}
	return "", fmt.Errorf("unsupported Content-Type %q (use application/json or application/xml)", mt)
}

// Marshal encodes v in the given format (XML gets the <?xml?> header).
func Marshal(f Format, v any) ([]byte, error) {
	if f == XML {
		data, err := xml.MarshalIndent(v, "", "  ")
		if err != nil {
			return nil, err
		}
		return append([]byte(xml.Header), data...), nil
	}
	return json.MarshalIndent(v, "", "  ")
}

// Unmarshal decodes exactly one JSON value or XML document from r. Unknown
// JSON fields are rejected, so typos in field names are reported.
func Unmarshal(r io.Reader, f Format, v any) error {
	if f == XML {
		return xml.NewDecoder(r).Decode(v)
	}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// StatusError is an error that already knows its HTTP status.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return e.Msg }

// DecodeBody reads the request body in the format named by Content-Type.
// Errors are *StatusError: 415 for an unsupported type, 413 for a body over
// MaxBodyBytes, 400 for a malformed document.
func DecodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	f, err := FormatOfContentType(r.Header.Get("Content-Type"))
	if err != nil {
		return &StatusError{Status: http.StatusUnsupportedMediaType, Msg: err.Error()}
	}
	body := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	if err := Unmarshal(body, f, v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) || strings.Contains(err.Error(), "request body too large") {
			return &StatusError{Status: http.StatusRequestEntityTooLarge, Msg: fmt.Sprintf("body exceeds %d bytes", MaxBodyBytes)}
		}
		return &StatusError{Status: http.StatusBadRequest, Msg: fmt.Sprintf("invalid %s body: %v", f, err)}
	}
	return nil
}

// DecodeResponse reads a response body in the format named by its Content-Type.
func DecodeResponse(resp *http.Response, v any) error {
	f, err := FormatOfContentType(resp.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	return Unmarshal(io.LimitReader(resp.Body, 16*MaxBodyBytes), f, v)
}

// Write sends v with the given status in format f. "Vary: Accept" tells any
// cache that the body depends on the Accept header.
func Write(w http.ResponseWriter, status int, f Format, v any) {
	data, err := Marshal(f, v)
	if err != nil {
		http.Error(w, "cannot encode response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", f.ContentType())
	w.Header().Add("Vary", "Accept")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}

// ErrorBody is the body of every error reply.
type ErrorBody struct {
	XMLName xml.Name `json:"-" xml:"error"`
	Status  int      `json:"status" xml:"status"`
	Message string   `json:"error" xml:"message"`
}

// Error sends an error reply in format f.
func Error(w http.ResponseWriter, status int, f Format, msg string) {
	if f == "" {
		f = JSON
	}
	Write(w, status, f, ErrorBody{Status: status, Message: msg})
}
