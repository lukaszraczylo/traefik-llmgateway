package traefikllmgateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// decodeJSONKeepNumbers is json.Unmarshal with numbers kept as json.Number,
// so integers above 2^53 are forwarded exactly.
func decodeJSONKeepNumbers(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid data after top-level JSON value")
	}
	return nil
}
