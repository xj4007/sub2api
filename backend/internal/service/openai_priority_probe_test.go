package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type priorityProbeHTTPStub struct {
	HTTPUpstream
	responses []*http.Response
	requests  []*http.Request
	bodies    [][]byte
}

func (p *priorityProbeHTTPStub) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	var body []byte
	if req != nil && req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	p.requests = append(p.requests, req)
	p.bodies = append(p.bodies, append([]byte(nil), body...))
	if len(p.responses) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	resp := p.responses[0]
	p.responses = p.responses[1:]
	return resp, nil
}

func newPriorityProbeSSEResponse() *http.Response {
	body := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_probe\"}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newPriorityProbeErrorResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newPriorityProbeJSONResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestReadOpenAIPriorityProbeTTFT(t *testing.T) {
	start := time.Now()
	resp := newPriorityProbeSSEResponse()
	ttft, err := readOpenAIPriorityProbeTTFT(resp, start, OpenAITTFTModeSemantic)
	require.NoError(t, err)
	require.GreaterOrEqual(t, ttft, 1)

	resp = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"event: response.created\n" +
				"data: {\"type\":\"response.created\"}\n\n")),
	}
	_, err = readOpenAIPriorityProbeTTFT(resp, time.Now(), OpenAITTFTModeSemantic)
	require.Error(t, err)

	resp = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"event: response.failed\n" +
				"data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n")),
	}
	_, err = readOpenAIPriorityProbeTTFT(resp, time.Now(), OpenAITTFTModeSemantic)
	require.Error(t, err)

	resp = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"event: response.created\n" +
				"data: {\"type\":\"response.created\"}\n\n" +
				"data: [DONE]\n\n")),
	}
	_, err = readOpenAIPriorityProbeTTFT(resp, time.Now(), OpenAITTFTModeSemantic)
	require.Error(t, err)

	resp = newPriorityProbeJSONResponse(`{"id":"resp_json","status":"completed","output":[]}`)
	ttft, err = readOpenAIPriorityProbeTTFT(resp, start, OpenAITTFTModeSemantic)
	require.NoError(t, err)
	require.GreaterOrEqual(t, ttft, 1)

	resp = newPriorityProbeJSONResponse(`{"error":{"message":"bad"}}`)
	_, err = readOpenAIPriorityProbeTTFT(resp, start, OpenAITTFTModeSemantic)
	require.Error(t, err)
}

func TestOpenAIGatewayService_RunOpenAIPriorityProbeRequiresConsecutiveHealthy(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	groupID := int64(103001)
	accountID := int64(54101)
	account := strictPriorityTestAccount(accountID, 1, groupID)
	account.Credentials = map[string]any{
		"api_key":  "sk-probe-test-key",
		"base_url": "https://probe.example.com",
	}
	account.Extra = map[string]any{
		"openai_responses_mode": "force_responses",
	}

	rawConfig := `{"enabled":true,"probe":{"enabled":true,"ttft_ms":10000,"success_count":3,"interval_seconds":30,"valid_seconds":900}}`
	cache := newOpenAIPriorityFullCacheStub(rawConfig)
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	upstream := &priorityProbeHTTPStub{responses: []*http.Response{
		newPriorityProbeSSEResponse(),
		newPriorityProbeSSEResponse(),
		newPriorityProbeSSEResponse(),
		newPriorityProbeErrorResponse(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`),
	}}
	svc := &OpenAIGatewayService{
		accountRepo:      stubOpenAIAccountRepo{accounts: []Account{account}},
		rateLimitService: &RateLimitService{tempUnschedCache: cache},
		httpUpstream:     upstream,
		cfg:              &config.Config{},
	}
	healthKey := openAIPriorityProbeKey(accountID, openAIPriorityModelToken("gpt-6.3-astra"))

	for i := 1; i <= 3; i++ {
		svc.runOpenAIPriorityProbe(accountID, "gpt-6.3-astra")
		health, ok := cache.getHealth(healthKey)
		require.True(t, ok)
		require.Equal(t, i, health.Successes)
		if i < 3 {
			require.Equal(t, openAIPriorityProbeStatusWarming, health.Status)
			require.Zero(t, health.ExpiresAtMs)
		} else {
			require.Equal(t, openAIPriorityProbeStatusHealthy, health.Status)
			require.Greater(t, health.ExpiresAtMs, time.Now().UnixMilli())
		}
		require.Greater(t, health.TTFTMs, 0)
	}
	require.Len(t, upstream.requests, 3)
	req := upstream.requests[0]
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "https://probe.example.com/v1/responses", req.URL.String())
	require.Equal(t, "Bearer sk-probe-test-key", req.Header.Get("Authorization"))
	require.Equal(t, "text/event-stream", req.Header.Get("Accept"))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(upstream.bodies[0], &payload))
	require.Equal(t, "gpt-6.3-astra", payload["model"])
	require.Equal(t, true, payload["stream"])
	require.Equal(t, float64(openAIPriorityProbeMaxOutputTokens), payload["max_output_tokens"])

	// 一次失败会清零连续健康计数。
	svc.runOpenAIPriorityProbe(accountID, "gpt-6.3-astra")
	health, ok := cache.getHealth(healthKey)
	require.True(t, ok)
	require.Equal(t, openAIPriorityProbeStatusFailed, health.Status)
	require.Zero(t, health.Successes)
	require.Zero(t, health.ExpiresAtMs)
	require.Contains(t, health.LastError, "429")
	require.Contains(t, health.LastError, "probe_http_status")

	// 失败后重新累计：两次成功仍只是 warming，不会直接 healthy。
	upstream.responses = []*http.Response{newPriorityProbeSSEResponse(), newPriorityProbeSSEResponse()}
	for i := 1; i <= 2; i++ {
		svc.runOpenAIPriorityProbe(accountID, "gpt-6.3-astra")
		health, ok = cache.getHealth(healthKey)
		require.True(t, ok)
		require.Equal(t, i, health.Successes)
		require.Equal(t, openAIPriorityProbeStatusWarming, health.Status)
	}
}

func TestOpenAIGatewayService_MaybeSchedulePriorityProbeRunsInBackground(t *testing.T) {
	t.Cleanup(resetOpenAIPrioritySchedulerConfigCacheForTest)
	groupID := int64(103003)
	accountID := int64(54301)
	account := strictPriorityTestAccount(accountID, 1, groupID)
	account.Credentials = map[string]any{
		"api_key":  "sk-probe-test-key",
		"base_url": "https://probe.example.com",
	}
	account.Extra = map[string]any{"openai_responses_mode": "force_responses"}
	rawConfig := `{"enabled":true,"probe":{"enabled":true,"ttft_ms":10000,"success_count":3,"interval_seconds":30,"valid_seconds":900}}`
	cache := newOpenAIPriorityFullCacheStub(rawConfig)
	cache.lockAllowed = true
	resetOpenAIPrioritySchedulerConfigCacheForTest()
	upstream := &priorityProbeHTTPStub{responses: []*http.Response{newPriorityProbeSSEResponse()}}
	svc := newPriorityV2TestService([]Account{account}, nil, schedulerTestConcurrencyCache{}, rawConfig, cache)
	svc.httpUpstream = upstream
	cfg := svc.openAIPrioritySchedulerConfig(context.Background())
	require.True(t, cfg.Enabled)

	svc.maybeScheduleOpenAIPriorityProbe(context.Background(), cfg, &account, "gpt-6.3-astra", openAIPriorityProbeHealth{}, time.Now().UnixMilli())
	healthKey := openAIPriorityProbeKey(accountID, openAIPriorityModelToken("gpt-6.3-astra"))
	require.Eventually(t, func() bool {
		health, ok := cache.getHealth(healthKey)
		return ok && health.Status == openAIPriorityProbeStatusWarming && health.Successes == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Len(t, upstream.requests, 1)
}

func TestOpenAIPriorityProbe_FailureEventAndTimeoutFail(t *testing.T) {
	account := strictPriorityTestAccount(54201, 1, 103002)
	account.Credentials = map[string]any{
		"api_key":  "sk-probe-test-key",
		"base_url": "https://probe.example.com",
	}
	account.Extra = map[string]any{"openai_responses_mode": "force_responses"}
	svc := &OpenAIGatewayService{httpUpstream: &priorityProbeHTTPStub{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"event: response.failed\n" +
					"data: {\"type\":\"response.failed\"}\n\n")),
		},
	}}}
	_, err := svc.executeOpenAIPriorityProbe(context.Background(), &account, "gpt-6.3-astra")
	require.Error(t, err)
}
