package internaljsonx

import "encoding/json"

// Marshal exists only under internal/jsonx, which is the single allowed JSON boundary.
func Marshal(v any) ([]byte, error) { return json.Marshal(v) }
