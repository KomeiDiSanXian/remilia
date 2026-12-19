package forbiddenjson

import "encoding/json"

// Marshal is a deliberately forbidden import fixture.
func Marshal(v any) ([]byte, error) { return json.Marshal(v) }
