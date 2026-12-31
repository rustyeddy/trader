package strategy

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readRun(body string) (runMessage, error) {
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)
	var in runMessage
	err := readMessage(bytes.NewReader(frame), &in)
	return in, err
}

func TestReadMessage_ASuppliedPolicyFieldIsNeverNullOrEmpty(t *testing.T) {
	for _, fields := range []string{
		`"policy":""`,
		`"policy":null`,
		`"Policy":""`,
		`"overrides":null`,
		`"overrides":{"sizing":""}`,
		`"overrides":{"sizing":null}`,
		`"overrides":{"risk_per_trade":null}`,
		`"overrides":{"max_order_notional":""}`,
		`"overrides":{"disable":null}`,
		`"overrides":{"disable":[""]}`,
		`"overrides":{"risk_per_trade":null},"overrides":{}`,
	} {
		_, err := readRun(`{"run":{` + fields + `}}`)
		assert.ErrorContains(t, err, "null or empty", fields)
	}
}

func TestReadMessage_APolicyRequestStaysStrict(t *testing.T) {
	in, err := readRun(`{"run":{"policy":"p","overrides":{"sizing":"stop_risk","disable":[]}}}`)
	require.NoError(t, err)
	assert.Equal(t, "p", in.Run.Policy)
	require.NotNil(t, in.Run.Overrides)
	assert.Equal(t, "stop_risk", in.Run.Overrides.Sizing)

	for _, body := range []string{`{"run":{},"x":1}`, `{"run":{"overrides":{"kelly":"1"}}}`} {
		_, err := readRun(body)
		assert.ErrorContains(t, err, "unknown field", body)
	}
}
