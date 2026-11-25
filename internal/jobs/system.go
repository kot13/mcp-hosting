package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SystemTestJobType is the only system job type registered in stage 001. It
// exercises the durable machinery without implementing later-stage features.
const SystemTestJobType = "core.system.noop"

// SystemTestPayload is the payload of SystemTestJobType. It must never contain
// secrets.
type SystemTestPayload struct {
	Message string `json:"message,omitempty"`
}

// SystemTestHandler validates the payload and does nothing else.
type SystemTestHandler struct{}

// Type implements Handler.
func (SystemTestHandler) Type() string { return SystemTestJobType }

// Handle implements Handler.
func (SystemTestHandler) Handle(_ context.Context, payload []byte) error {
	if len(strings.TrimSpace(string(payload))) == 0 {
		return errors.New("jobs: empty payload")
	}
	var decoded SystemTestPayload
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("jobs: invalid %s payload: %w", SystemTestJobType, err)
	}
	if utf8.RuneCountInString(decoded.Message) > 256 {
		return errors.New("jobs: message must be at most 256 characters")
	}
	return nil
}

// SystemHandlers returns the handlers registered by the stage 001 Core.
func SystemHandlers() []Handler { return []Handler{SystemTestHandler{}} }
