package gm

import (
	"bytes"
	"encoding/json"
	"io"
)

// safeKeys are the libgm log fields that may be written. libgm also logs raw
// phone data under various names, so anything not listed here is dropped.
var safeKeys = map[string]bool{
	"level": true, "time": true, "component": true, "message": true,
	"action": true, "message_action": true, "event_type": true, "type": true,
	"status_code": true, "statusCode": true, "attempt": true, "retry_in": true,
	"sleep_seconds": true, "disconnected_at": true, "listen_id": true, "error_count": true,
	"duration": true, "count": true,
}

// redactingWriter keeps only safe fields of libgm's JSON log lines.
type redactingWriter struct{ w io.Writer }

func (r redactingWriter) Write(p []byte) (int, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(p), &obj); err != nil {
		// Not a JSON object: drop it rather than risk writing payload data.
		return len(p), nil
	}
	for k, v := range obj {
		// Objects and arrays could hold anything, whatever they're called.
		if !safeKeys[k] || bytes.HasPrefix(v, []byte("{")) || bytes.HasPrefix(v, []byte("[")) {
			obj[k] = json.RawMessage(`"[redacted]"`)
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return len(p), nil
	}
	_, err = r.w.Write(append(out, '\n'))
	return len(p), err
}
