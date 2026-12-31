package strategy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// UnmarshalJSON refuses a research policy field the request supplies as null or
// as an empty string, which the decoded RunRequest could not tell from one it
// left out: such a run is refused, never made with the defaults. Otherwise it
// decodes as strictly as readMessage does.
func (m *runMessage) UnmarshalJSON(data []byte) error {
	if err := checkPolicyFields(json.NewDecoder(bytes.NewReader(data)), nil); err != nil {
		return err
	}
	type plain runMessage // without this method
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*plain)(m))
}

// checkPolicyFields reads the next value of dec, at path, token by token, so that
// a repeated key is checked every time it appears.
func checkPolicyFields(dec *json.Decoder, path []string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, nested := tok.(json.Delim)
	if !nested {
		if (tok == nil || tok == "") && isPolicyField(path) {
			return fmt.Errorf("%s is null or empty: leave it out to inherit", strings.Join(path, "."))
		}
		return nil
	}
	for dec.More() {
		key := "[]"
		if delim == '{' {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			name, ok := t.(string)
			if !ok {
				return errors.New("an object key is not a string")
			}
			key = name
		}
		if err := checkPolicyFields(dec, append(path, key)); err != nil {
			return err
		}
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

// isPolicyField reports whether path is run.policy, run.overrides or anything
// inside the overrides. Names match as encoding/json matches them, without case.
func isPolicyField(path []string) bool {
	if len(path) < 2 || !strings.EqualFold(path[0], "run") {
		return false
	}
	return len(path) == 2 && strings.EqualFold(path[1], "policy") || strings.EqualFold(path[1], "overrides")
}
