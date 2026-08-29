package extmsg

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// HTTPAdapter implements TransportAdapter by forwarding publish requests
// to an external HTTP service at callbackURL. Used for out-of-process
// adapters that register via the API.
type HTTPAdapter struct {
	name         string
	callbackURL  string
	capabilities AdapterCapabilities
	client       *http.Client
}

// NewHTTPAdapter creates an HTTPAdapter that forwards to callbackURL.
func NewHTTPAdapter(name, callbackURL string, caps AdapterCapabilities) *HTTPAdapter {
	return &HTTPAdapter{
		name:         name,
		callbackURL:  callbackURL,
		capabilities: caps,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// Name returns the adapter name.
func (a *HTTPAdapter) Name() string { return a.name }

// Capabilities returns the adapter capabilities.
func (a *HTTPAdapter) Capabilities() AdapterCapabilities { return a.capabilities }

// VerifyAndNormalizeInbound is not used for HTTP adapters — out-of-process
// adapters verify and normalize on their side before posting to the API.
func (a *HTTPAdapter) VerifyAndNormalizeInbound(_ context.Context, _ InboundPayload) (*ExternalInboundMessage, error) {
	return nil, fmt.Errorf("HTTP adapter %q does not support raw inbound verification: %w", a.name, ErrAdapterUnsupported)
}

// Publish forwards a publish request to the adapter's callback URL.
func (a *HTTPAdapter) Publish(ctx context.Context, req PublishRequest) (*PublishReceipt, error) {
	return publishHTTP(a, ctx, req)
}

func publishHTTP(a *HTTPAdapter, ctx context.Context, req PublishRequest) (*PublishReceipt, error) {
	if a.callbackURL == "" {
		return publishFailureReceipt(req, PublishFailureUnsupported), nil
	}

	httpReq, err := newJSONPost(ctx, a.callbackURL+"/publish", req, "marshaling publish request")
	if err != nil {
		return nil, err
	}

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return publishFailureReceipt(req, PublishFailureTransient), nil
	}
	defer resp.Body.Close() //nolint:errcheck

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return publishFailureReceipt(req, PublishFailureTransient), nil
	}

	if resp.StatusCode >= 400 {
		return publishFailureReceipt(req, publishFailureKind(resp.StatusCode)), nil
	}

	var receipt PublishReceipt
	if err := json.Unmarshal(respBody, &receipt); err != nil {
		// Malformed 2xx body — cannot confirm delivery.
		return publishFailureReceipt(req, PublishFailureTransient), nil
	}
	return &receipt, nil
}

func newJSONPost(ctx context.Context, url string, payload any, marshalContext string) (*http.Request, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", marshalContext, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("creating HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	return httpReq, nil
}

func publishFailureReceipt(req PublishRequest, kind PublishFailureKind) *PublishReceipt {
	return &PublishReceipt{
		Conversation: req.Conversation,
		Delivered:    false,
		FailureKind:  kind,
	}
}

func publishFailureKind(statusCode int) PublishFailureKind {
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return PublishFailureAuth
	case statusCode == http.StatusNotFound:
		return PublishFailureNotFound
	case statusCode == http.StatusTooManyRequests:
		return PublishFailureRateLimited
	case statusCode >= 400 && statusCode < 500:
		return PublishFailurePermanent
	default:
		return PublishFailureTransient
	}
}

// EnsureChildConversation forwards a child conversation request to the
// adapter's callback URL.
func (a *HTTPAdapter) EnsureChildConversation(ctx context.Context, ref ConversationRef, label string) (*ConversationRef, error) {
	return ensureChildConversationHTTP(a, ctx, ref, label)
}

func ensureChildConversationHTTP(a *HTTPAdapter, ctx context.Context, ref ConversationRef, label string) (*ConversationRef, error) {
	if a.callbackURL == "" {
		return nil, ErrAdapterUnsupported
	}

	httpReq, err := newJSONPost(ctx, a.callbackURL+"/child-conversation", map[string]any{
		"conversation": ref,
		"label":        label,
	}, "marshaling request")
	if err != nil {
		return nil, err
	}

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("adapter returned status %d", resp.StatusCode)
	}

	var childRef ConversationRef
	if err := json.NewDecoder(resp.Body).Decode(&childRef); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return &childRef, nil
}
