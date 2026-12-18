package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
)

// ChatBody returns the JSON body for one chat completions target: the client body with model set to
// the target's model, and the keys of params (a JSON object, or empty) merged over it. This is a
// shallow merge: a key of params replaces the whole value. A key with the value null is deleted.
func ChatBody(client map[string]json.RawMessage, model string, params json.RawMessage) ([]byte, error) {
	body := make(map[string]json.RawMessage, len(client)+1)
	maps.Copy(body, client)
	return withParams(body, model, params)
}

// withParams sets the model of body, merges params over it like ChatBody, and returns the JSON.
func withParams(body map[string]json.RawMessage, model string, params json.RawMessage) ([]byte, error) {
	body["model"], _ = json.Marshal(model) // a string always marshals
	if len(params) > 0 {
		var over map[string]json.RawMessage
		if err := json.Unmarshal(params, &over); err != nil {
			return nil, fmt.Errorf("params: %w", err)
		}
		for k, v := range over {
			if string(v) == "null" {
				delete(body, k)
			} else {
				body[k] = v
			}
		}
	}
	return json.Marshal(body)
}

// NewChatRequest builds the chat completions request for an openai-type upstream.
func NewChatRequest(ctx context.Context, baseURL, apiKey, userAgent string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	return req, nil
}
