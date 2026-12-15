// Package apns sends Apple push notifications for txco://push/apns
// (docs/advanced/push-apns.md): one request to Apple's HTTP/2 API for one
// device, signed with a token the chassis makes from the tenant's own key.
//
// It holds what the op needs beyond the op's own bookkeeping: the request
// as an op writes it (Parse), Apple's key (ParseKey), and a Sender that
// keeps one connection pool, and one token, per tenant, environment, team,
// key and key fingerprint. Apple ties a connection to one team on its
// first push, so pools are never shared across those.
package apns

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// Environments: Apple's production API, or its sandbox, which takes the
// device tokens of development builds.
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

const (
	// DefaultInto is where the answer lands without `into`.
	DefaultInto = "_apns"
	// DefaultPushType is the push type without `push_type`.
	DefaultPushType = "alert"
	// MaxPayloadBytes is Apple's limit on a payload, MaxVoIPPayloadBytes
	// a voip push's.
	MaxPayloadBytes     = 4096
	MaxVoIPPayloadBytes = 5120
	// MaxDeviceChars bounds a device token. Apple says not to assume a
	// length; today's are 64 hex characters.
	MaxDeviceChars = 400
	// MaxCollapseIDBytes is Apple's limit on apns-collapse-id.
	MaxCollapseIDBytes = 64
	// MaxExpiresIn is the longest Apple stores a push: 30 days.
	MaxExpiresIn = 30 * 24 * 60 * 60
	// maxTopicChars bounds a topic: a bundle ID and a push type's suffix.
	maxTopicChars = 255
)

// Request is one push, checked. Payload is compact JSON.
type Request struct {
	KeyID       string
	TeamID      string
	Environment string
	Device      string // lowercase hex
	Topic       string
	PushType    string
	Payload     []byte
	Priority    int // 0: Apple's default (10)
	ExpiresIn   int // seconds from now; meaningful when HasExpiry
	HasExpiry   bool
	CollapseID  string
	ID          string // apns-id, lowercase; "" lets Apple make one
}

var (
	opKeys = map[string]bool{
		"key_id": true, "team_id": true, "environment": true, "device": true,
		"topic": true, "push_type": true, "payload": true, "priority": true,
		"expires_in": true, "collapse_id": true, "id": true,
	}
	// chassisKeys are the chassis's own WITH keys: not the op's, and
	// passed (as txco://web/search passes them). `secrets` carries the
	// key's slot.
	chassisKeys = map[string]bool{
		"into": true, "timeout": true, "mode": true, "redact": true, "omit": true,
		"secrets": true, "grant": true, "debug": true, "comment": true, "note": true,
		"stream": true, "max_duration": true, "continue_after": true,
		"checkpoint": true, "join_at_scope": true, "trace_tags": true, "trace_secret": true,
	}
	// pushTypes are Apple's apns-push-type values.
	pushTypes = map[string]bool{
		"alert": true, "background": true, "liveactivity": true, "voip": true,
		"complication": true, "fileprovider": true, "location": true, "mdm": true,
		"pushtotalk": true, "widgets": true, "controls": true,
	}
	appleID    = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	hexShape   = regexp.MustCompile(`^[0-9a-f]+$`)
	topicShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	uuidShape  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Parse reads and checks a push from the calling op's WITH. An optional field set
// to null is one not given: txcl can't leave a WITH key out when the path
// behind it is missing.
func Parse(meta []byte) (Request, *Error) {
	req := Request{PushType: DefaultPushType}
	if len(meta) > 0 && !gjson.ValidBytes(meta) {
		return req, invalid("the request does not parse")
	}
	var bad *Error
	gjson.ParseBytes(meta).ForEach(func(k, _ gjson.Result) bool {
		if key := k.String(); !opKeys[key] && !chassisKeys[key] {
			bad = invalid("`%s` is not a field of this operation", key)
			return false
		}
		return true
	})
	if bad != nil {
		return req, bad
	}
	given := func(key string) (gjson.Result, bool) {
		v := gjson.GetBytes(meta, key)
		return v, v.Exists() && v.Type != gjson.Null
	}
	str := func(key string) (string, *Error) {
		v, ok := given(key)
		if !ok {
			return "", invalid("`%s` is required", key)
		}
		if v.Type != gjson.String {
			return "", invalid("`%s` must be a string", key)
		}
		return strings.TrimSpace(v.Str), nil
	}

	var e *Error
	if req.KeyID, e = str("key_id"); e != nil {
		return req, e
	}
	if !appleID.MatchString(req.KeyID) {
		return req, invalid("`key_id` must be Apple's 10-character Key ID (capital letters and digits)")
	}
	if req.TeamID, e = str("team_id"); e != nil {
		return req, e
	}
	if !appleID.MatchString(req.TeamID) {
		return req, invalid("`team_id` must be Apple's 10-character Team ID (capital letters and digits)")
	}
	if req.Environment, e = str("environment"); e != nil {
		return req, e
	}
	if req.Environment != EnvProduction && req.Environment != EnvDevelopment {
		return req, invalid("`environment` must be %s or %s", EnvProduction, EnvDevelopment)
	}
	if req.Device, e = str("device"); e != nil {
		return req, e
	}
	req.Device = strings.ToLower(req.Device)
	if n := len(req.Device); n == 0 || n%2 != 0 || n > MaxDeviceChars || !hexShape.MatchString(req.Device) {
		return req, invalid("`device` must be a device token in hex: an even number of hex digits, at most %d", MaxDeviceChars)
	}
	if req.Topic, e = str("topic"); e != nil {
		return req, e
	}
	if len(req.Topic) > maxTopicChars || !topicShape.MatchString(req.Topic) {
		return req, invalid("`topic` must be the app's bundle ID, with Apple's suffix where the push type needs one")
	}

	if v, ok := given("push_type"); ok {
		t := strings.ToLower(strings.TrimSpace(v.String()))
		if v.Type != gjson.String || !pushTypes[t] {
			return req, invalid("`push_type` must be one of Apple's push types, such as alert or background")
		}
		req.PushType = t
	}

	p, ok := given("payload")
	if !ok {
		return req, invalid("`payload` is required")
	}
	if !p.IsObject() {
		return req, invalid("`payload` must be a JSON object, such as {\"aps\": {\"alert\": …}}")
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(p.Raw)); err != nil {
		return req, invalid("`payload` is not valid JSON")
	}
	limit := MaxPayloadBytes
	if req.PushType == "voip" {
		limit = MaxVoIPPayloadBytes
	}
	if buf.Len() > limit {
		return req, invalid("`payload` is %d bytes; Apple takes at most %d", buf.Len(), limit)
	}
	req.Payload = buf.Bytes()

	if v, ok := given("priority"); ok {
		n, whole := wholeNumber(v)
		if !whole || (n != 10 && n != 5 && n != 1) {
			return req, invalid("`priority` must be 10, 5 or 1")
		}
		req.Priority = n
	}
	if v, ok := given("expires_in"); ok {
		n, whole := wholeNumber(v)
		if !whole || n < 0 || n > MaxExpiresIn {
			return req, invalid("`expires_in` must be whole seconds from 0 to %d (30 days)", MaxExpiresIn)
		}
		req.ExpiresIn, req.HasExpiry = n, true
	}
	if v, ok := given("collapse_id"); ok {
		if v.Type != gjson.String || v.Str == "" || len(v.Str) > MaxCollapseIDBytes {
			return req, invalid("`collapse_id` must be a string of 1 to %d bytes", MaxCollapseIDBytes)
		}
		req.CollapseID = v.Str
	}
	if v, ok := given("id"); ok {
		id := strings.ToLower(strings.TrimSpace(v.String()))
		if v.Type != gjson.String || !uuidShape.MatchString(id) {
			return req, invalid("`id` must be a canonical UUID (8-4-4-4-12 hex digits)")
		}
		req.ID = id
	}
	return req, nil
}

// wholeNumber reads a whole number, or one written as a string.
func wholeNumber(v gjson.Result) (int, bool) {
	switch v.Type {
	case gjson.Number:
		if v.Num != float64(int(v.Num)) {
			return 0, false
		}
		return int(v.Num), true
	case gjson.String:
		s := strings.TrimSpace(v.Str)
		if s == "" || len(s) > 9 {
			return 0, false
		}
		n := 0
		for _, c := range s {
			if c < '0' || c > '9' {
				return 0, false
			}
			n = n*10 + int(c-'0')
		}
		return n, true
	}
	return 0, false
}

func invalid(format string, args ...any) *Error {
	return Errorf(CodeInvalidRequest, format, args...)
}

// Error codes, as the op reports them after its "txco_apns_" prefix.
// Each means nothing was sent, or nothing came back.
const (
	CodeInvalidRequest = "invalid_request"
	CodeMissingSecret  = "missing_secret"
	CodeBadKey         = "bad_key"
	CodeDisabled       = "disabled"
	CodeNoTenant       = "no_tenant"
	CodeBusy           = "busy"
	CodeRateLimited    = "rate_limited"
	CodeTimeout        = "timeout"
	CodeUnreachable    = "unreachable"
	CodeInternal       = "internal_error"
)

// Error is a push that wasn't sent, or got no answer, as the calling op
// sees it at `into`. Message is fixed text for the op's author: never a
// key, a token, a device token or an address.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("apns: %s: %s", e.Code, e.Message) }

// Errorf builds an Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}
