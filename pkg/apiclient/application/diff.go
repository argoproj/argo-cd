package application

import "encoding/json"

// MarshalJSON keeps the empty result explicit even after a protobuf round trip
// turns an empty repeated field into nil.
func (r ApplicationDiffResponse) MarshalJSON() ([]byte, error) {
	if len(r.Items) == 0 {
		return []byte(`{"items":[]}`), nil
	}
	type response ApplicationDiffResponse
	return json.Marshal(response(r))
}
