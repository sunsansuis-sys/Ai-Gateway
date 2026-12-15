//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type rateLimitIfLaterRepoStub struct {
	mockAccountRepoForGemini
	setRateLimitedCalls        int
	setRateLimitedIfLaterCalls int
	persistedResetAt           *time.Time
}

func (r *rateLimitIfLaterRepoStub) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.setRateLimitedCalls++
	cp := resetAt
	r.persistedResetAt = &cp
	return nil
}

func (r *rateLimitIfLaterRepoStub) SetRateLimitedIfLater(_ context.Context, _ int64, resetAt time.Time) error {
	r.setRateLimitedIfLaterCalls++
	if r.persistedResetAt == nil || resetAt.After(*r.persistedResetAt) {
		cp := resetAt
		r.persistedResetAt = &cp
	}
	return nil
}

func (r *rateLimitIfLaterRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	return &Account{ID: id, RateLimitResetAt: cloneTimePtr(r.persistedResetAt)}, nil
}

func TestParseExplicit429ResetTime_FormatsAndVendors(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC)

	t.Run("retry_after_integer_and_fractional_seconds", func(t *testing.T) {
		got, src, ok := parseExplicit429ResetTime(http.Header{"Retry-After": []string{"30"}}, now)
		require.True(t, ok)
		require.Equal(t, "retry-after", src)
		require.Equal(t, now.Add(30*time.Second), got)

		gotFrac, _, ok := parseExplicit429ResetTime(http.Header{"Retry-After": []string{"2.5"}}, now)
		require.True(t, ok)
		require.Equal(t, now.Add(2500*time.Millisecond), gotFrac)
	})

	t.Run("retry_after_http_date_formats", func(t *testing.T) {
		target := now.Add(45 * time.Second)
		// RFC 1123 / IMF-fixdate
		got1123, src, ok := parseExplicit429ResetTime(http.Header{
			"Retry-After": []string{target.Format(http.TimeFormat)},
		}, now)
		require.True(t, ok)
		require.Equal(t, "retry-after", src)
		require.True(t, got1123.Equal(target))

		// RFC 850
		got850, _, ok := parseExplicit429ResetTime(http.Header{
			"Retry-After": []string{target.Format(time.RFC850)},
		}, now)
		require.True(t, ok)
		require.True(t, got850.Equal(target))

		// ANSI C asctime
		gotANSIC, _, ok := parseExplicit429ResetTime(http.Header{
			"Retry-After": []string{target.Format(time.ANSIC)},
		}, now)
		require.True(t, ok)
		require.True(t, gotANSIC.Equal(target))
	})

	t.Run("retry_after_ms", func(t *testing.T) {
		got, src, ok := parseExplicit429ResetTime(http.Header{"Retry-After-Ms": []string{"1750"}}, now)
		require.True(t, ok)
		require.Equal(t, "retry-after-ms", src)
		require.Equal(t, now.Add(1750*time.Millisecond), got)
	})

	t.Run("vendor_reset_headers", func(t *testing.T) {
		futureUnix := now.Add(50 * time.Second)
		futureUnixMs := now.Add(65*time.Second + 250*time.Millisecond)
		futureRFC3339 := now.Add(80 * time.Second)

		cases := []struct {
			name       string
			headers    http.Header
			wantSource string
			wantReset  time.Time
		}{
			{
				name:       "openai_duration_requests",
				headers:    http.Header{"X-Ratelimit-Reset-Requests": []string{"2s"}},
				wantSource: "x-ratelimit-reset-requests",
				wantReset:  now.Add(2 * time.Second),
			},
			{
				name:       "openai_compound_duration_tokens",
				headers:    http.Header{"X-Ratelimit-Reset-Tokens": []string{"1m30.5s"}},
				wantSource: "x-ratelimit-reset-tokens",
				wantReset:  now.Add(90*time.Second + 500*time.Millisecond),
			},
			{
				name:       "hyphenated_x_rate_limit_duration",
				headers:    http.Header{"X-Rate-Limit-Reset-Requests": []string{"750ms"}},
				wantSource: "x-rate-limit-reset-requests",
				wantReset:  now.Add(750 * time.Millisecond),
			},
			{
				name:       "ietf_ratelimit_reset_delta_seconds",
				headers:    http.Header{"RateLimit-Reset": []string{"25"}},
				wantSource: "ratelimit-reset",
				wantReset:  now.Add(25 * time.Second),
			},
			{
				name:       "x_ratelimit_reset_unix_seconds",
				headers:    http.Header{"X-RateLimit-Reset": []string{strconv.FormatInt(futureUnix.Unix(), 10)}},
				wantSource: "x-ratelimit-reset",
				wantReset:  futureUnix,
			},
			{
				name:       "x_ratelimit_reset_unix_milliseconds",
				headers:    http.Header{"X-RateLimit-Reset": []string{strconv.FormatInt(futureUnixMs.UnixMilli(), 10)}},
				wantSource: "x-ratelimit-reset",
				wantReset:  futureUnixMs,
			},
			{
				name:       "anthropic_api_requests_reset_rfc3339",
				headers:    http.Header{"Anthropic-Ratelimit-Requests-Reset": []string{futureRFC3339.Format(time.RFC3339)}},
				wantSource: "anthropic-ratelimit-requests-reset",
				wantReset:  futureRFC3339,
			},
			{
				name:       "anthropic_api_output_tokens_reset_rfc3339",
				headers:    http.Header{"Anthropic-Ratelimit-Output-Tokens-Reset": []string{futureRFC3339.Format(time.RFC3339Nano)}},
				wantSource: "anthropic-ratelimit-output-tokens-reset",
				wantReset:  futureRFC3339,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, src, ok := parseExplicit429ResetTime(tc.headers, now)
				require.True(t, ok)
				require.Equal(t, tc.wantSource, src)
				require.True(t, got.Equal(tc.wantReset), "got %v, want %v", got, tc.wantReset)
			})
		}
	})

	t.Run("remaining_quota_guard_skips_unexhausted_bucket", func(t *testing.T) {
		headers := http.Header{}
		headers.Set("x-ratelimit-remaining-requests", "499")
		headers.Set("x-ratelimit-reset-requests", "6ms")
		headers.Set("x-ratelimit-remaining-tokens", "0")
		headers.Set("x-ratelimit-reset-tokens", "35s")

		got, src, ok := parseExplicit429ResetTime(headers, now)
		require.True(t, ok)
		require.Equal(t, "x-ratelimit-reset-tokens", src)
		require.Equal(t, now.Add(35*time.Second), got)

		// When requests is exhausted (10s) and tokens still has plenty of headroom (60s),
		// the non-exhausted 60s token window metadata must not be misread as the reset.
		headers2 := http.Header{}
		headers2.Set("x-ratelimit-remaining-requests", "0")
		headers2.Set("x-ratelimit-reset-requests", "10s")
		headers2.Set("x-ratelimit-remaining-tokens", "50000")
		headers2.Set("x-ratelimit-reset-tokens", "60s")

		got2, src2, ok2 := parseExplicit429ResetTime(headers2, now)
		require.True(t, ok2)
		require.Equal(t, "x-ratelimit-reset-requests", src2)
		require.Equal(t, now.Add(10*time.Second), got2)
	})

	t.Run("multiple_valid_directives_keep_longest", func(t *testing.T) {
		headers := http.Header{}
		headers.Set("Retry-After", "30")
		headers.Set("x-ratelimit-remaining-requests", "0")
		headers.Set("x-ratelimit-reset-requests", "5s")

		got, src, ok := parseExplicit429ResetTime(headers, now)
		require.True(t, ok)
		require.Equal(t, "retry-after", src)
		require.Equal(t, now.Add(30*time.Second), got)
	})

	t.Run("invalid_values_rejected", func(t *testing.T) {
		invalids := []http.Header{
			nil,
			{},
			{"Retry-After": []string{""}},
			{"Retry-After": []string{"   "}},
			{"Retry-After": []string{"0"}},
			{"Retry-After": []string{"-5"}},
			{"Retry-After": []string{"-0.5"}},
			{"Retry-After": []string{"NaN"}},
			{"Retry-After": []string{"Inf"}},
			{"Retry-After": []string{"-Inf"}},
			{"Retry-After": []string{"invalid-value"}},
			{"Retry-After": []string{"99999999999"}},
			{"Retry-After": []string{now.Add(-10 * time.Second).Format(http.TimeFormat)}},
			{"Retry-After": []string{now.Format(http.TimeFormat)}},
			{"Retry-After-Ms": []string{"0"}},
			{"Retry-After-Ms": []string{"-200"}},
			{"Retry-After-Ms": []string{"NaN"}},
			{"Retry-After-Ms": []string{"abc"}},
			{"X-Ratelimit-Reset-Requests": []string{"0s"}},
			{"X-Ratelimit-Reset-Requests": []string{"-5s"}},
			{"X-Ratelimit-Reset-Requests": []string{"2s trailing-garbage"}},
			{"X-RateLimit-Reset": []string{strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)}},
			{"X-RateLimit-Reset": []string{strconv.FormatInt(now.Add(-time.Minute).UnixMilli(), 10)}},
			{"Anthropic-Ratelimit-Requests-Reset": []string{now.Add(-time.Second).Format(time.RFC3339)}},
			{"X-Cache-Reset": []string{"30"}},
		}

		for i, h := range invalids {
			_, _, ok := parseExplicit429ResetTime(h, now)
			require.False(t, ok, "case %d (%v) should be rejected", i, h)
		}
		require.Nil(t, parseRetryAfterResetTime(http.Header{"Retry-After": []string{"NaN"}}, now))
		require.Nil(t, parseRetryAfterResetTime(http.Header{"Retry-After": []string{"-1"}}, now))
		require.Nil(t, parseRetryAfterResetTime(http.Header{"Retry-After": []string{now.Add(-time.Minute).Format(http.TimeFormat)}}, now))
	})
}

func TestHandle429_ExecutesLiteralExplicitRetryAndResetDurations(t *testing.T) {
	// Configure DB fallback to 12s (and also test disabled fallback) to prove
	// explicit Retry-After / reset headers execute their literal duration (both <5s
	// and >12s), rather than falling back to 5s or 12s.
	cases := []struct {
		name            string
		platform        string
		fallbackEnabled bool
		fallbackSeconds int
		buildHeaders    func(now time.Time) http.Header
		wantWait        time.Duration
		tolerance       time.Duration
	}{
		{
			name:            "openai_retry_after_short_2s_not_inflated_to_fallback",
			platform:        PlatformOpenAI,
			fallbackEnabled: true,
			fallbackSeconds: 12,
			buildHeaders:    func(time.Time) http.Header { return http.Header{"Retry-After": []string{"2"}} },
			wantWait:        2 * time.Second,
			tolerance:       time.Second,
		},
		{
			name:            "openai_retry_after_long_35s_not_shortened_to_fallback",
			platform:        PlatformOpenAI,
			fallbackEnabled: true,
			fallbackSeconds: 5,
			buildHeaders:    func(time.Time) http.Header { return http.Header{"Retry-After": []string{"35"}} },
			wantWait:        35 * time.Second,
			tolerance:       time.Second,
		},
		{
			name:            "openai_retry_after_http_date_honored_even_when_fallback_disabled",
			platform:        PlatformOpenAI,
			fallbackEnabled: false,
			fallbackSeconds: 5,
			buildHeaders: func(now time.Time) http.Header {
				target := now.Add(25 * time.Second).UTC().Truncate(time.Second)
				return http.Header{"Retry-After": []string{target.Format(http.TimeFormat)}}
			},
			wantWait:  24 * time.Second,
			tolerance: 2 * time.Second,
		},
		{
			name:            "openai_x_ratelimit_reset_requests_duration",
			platform:        PlatformOpenAI,
			fallbackEnabled: true,
			fallbackSeconds: 5,
			buildHeaders:    func(time.Time) http.Header { return http.Header{"X-Ratelimit-Reset-Requests": []string{"18s"}} },
			wantWait:        18 * time.Second,
			tolerance:       time.Second,
		},
		{
			name:            "anthropic_api_rfc3339_tokens_reset",
			platform:        PlatformAnthropic,
			fallbackEnabled: true,
			fallbackSeconds: 5,
			buildHeaders: func(now time.Time) http.Header {
				return http.Header{"Anthropic-Ratelimit-Tokens-Reset": []string{now.Add(42 * time.Second).UTC().Format(time.RFC3339Nano)}}
			},
			wantWait:  42 * time.Second,
			tolerance: time.Second,
		},
		{
			name:            "deepseek_retry_after_ms",
			platform:        PlatformDeepseek,
			fallbackEnabled: true,
			fallbackSeconds: 5,
			buildHeaders:    func(time.Time) http.Header { return http.Header{"Retry-After-Ms": []string{"16500"}} },
			wantWait:        16500 * time.Millisecond,
			tolerance:       time.Second,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			accountRepo := &rateLimit429AccountRepoStub{}
			settingRepo := newMockSettingRepo()
			rawSettings, _ := json.Marshal(RateLimit429CooldownSettings{
				Enabled:         tc.fallbackEnabled,
				CooldownSeconds: tc.fallbackSeconds,
			})
			settingRepo.data[SettingKeyRateLimit429CooldownSettings] = string(rawSettings)

			svc := NewRateLimitService(accountRepo, nil, &config.Config{}, nil, nil)
			svc.SetSettingService(NewSettingService(settingRepo, &config.Config{}))

			// Enable AIMD concurrency cooldown in context as well to verify explicit
			// directives bypass AIMD exemption AND execute literal upstream wait.
			feedback := &policyFeedback{handled: true}
			ctx := context.WithValue(context.Background(), concurrencyCooldownKey{}, feedback)
			account := &Account{ID: 88, Platform: tc.platform, Type: AccountTypeAPIKey, Concurrency: 16}

			now := time.Now()
			svc.handle429(ctx, account, tc.buildHeaders(now), []byte(`{"error":{"code":"concurrency_limit_exceeded","message":"overloaded"}}`))

			require.Zero(t, feedback.calls, "explicit wait directive must not invoke AIMD cooldown exemption")
			require.Equal(t, 1, accountRepo.rateLimitCalls)
			require.WithinDuration(t, now.Add(tc.wantWait), accountRepo.lastRateLimitReset, tc.tolerance)
		})
	}
}

func TestHandle429_InvalidExplicitHeadersFallbackSafelyWithoutLeakingSecrets(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	secretHeader := "api_key=sk-live-super-secret-value"
	for _, headers := range []http.Header{
		{"Retry-After": []string{secretHeader}},
		{"Retry-After": []string{"0"}},
		{"Retry-After": []string{"-10"}},
		{"Retry-After": []string{time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)}},
		{"X-Ratelimit-Reset-Requests": []string{secretHeader}},
		{"Anthropic-Ratelimit-Unified-Reset": []string{secretHeader}},
	} {
		accountRepo := &rateLimit429AccountRepoStub{}
		svc := NewRateLimitService(accountRepo, nil, &config.Config{}, nil, nil)
		feedback := &policyFeedback{handled: true}
		ctx := context.WithValue(context.Background(), concurrencyCooldownKey{}, feedback)
		account := &Account{ID: 91, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 16}

		before := time.Now()
		svc.handle429(ctx, account, headers, []byte(`{"error":{"code":"concurrency_limit_exceeded"}}`))
		after := time.Now()

		require.Zero(t, feedback.calls, "malformed explicit retry/reset header must fail-safe to fallback cooldown")
		require.Equal(t, 1, accountRepo.rateLimitCalls)
		require.True(t, !accountRepo.lastRateLimitReset.Before(before.Add(5*time.Second)) && !accountRepo.lastRateLimitReset.After(after.Add(5*time.Second)))
	}

	require.NotContains(t, logBuf.String(), "sk-live-super-secret-value", "logs must never echo raw unparsed header values")
}

func TestHandle429_InvalidUnifiedResetDoesNotDiscardValidRetryAfter(t *testing.T) {
	accountRepo := &rateLimit429AccountRepoStub{}
	svc := NewRateLimitService(accountRepo, nil, &config.Config{}, nil, nil)
	account := &Account{ID: 92, Platform: PlatformAnthropic, Type: AccountTypeOAuth}

	headers := http.Header{}
	headers.Set("anthropic-ratelimit-unified-reset", "not-a-timestamp")
	headers.Set("Retry-After", "40")

	before := time.Now()
	svc.handle429(context.Background(), account, headers, []byte(`{"error":{"type":"rate_limit_error"}}`))

	require.Equal(t, 1, accountRepo.rateLimitCalls)
	require.WithinDuration(t, before.Add(40*time.Second), accountRepo.lastRateLimitReset, time.Second)
}

func TestHandle429_NeverShortensExistingOrConcurrentValidCooldown(t *testing.T) {
	t.Run("if_later_repository_preserves_longer_cooldown", func(t *testing.T) {
		repo := &rateLimitIfLaterRepoStub{}
		svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		gateway := &OpenAIGatewayService{rateLimitService: svc}
		svc.SetAccountRuntimeBlocker(gateway)

		account := &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		start := time.Now()

		// 1) First 429 carries an explicit 60s Retry-After.
		svc.handle429(context.Background(), account, http.Header{"Retry-After": []string{"60"}}, []byte(`{"error":{"message":"rate limit"}}`))
		require.Equal(t, 1, repo.setRateLimitedIfLaterCalls)
		require.NotNil(t, repo.persistedResetAt)
		firstReset := *repo.persistedResetAt
		require.WithinDuration(t, start.Add(60*time.Second), firstReset, time.Second)

		// 2) Concurrent/later 429 without headers (5s fallback) must NOT shorten 60s.
		staleSnapshot := &Account{ID: 101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		svc.handle429(context.Background(), staleSnapshot, http.Header{}, []byte(`{"error":{"message":"rate limit"}}`))
		require.Equal(t, firstReset, *repo.persistedResetAt)

		// 3) Shorter explicit Retry-After (10s) must also NOT shorten 60s.
		svc.handle429(context.Background(), staleSnapshot, http.Header{"Retry-After": []string{"10"}}, []byte(`{"error":{"message":"rate limit"}}`))
		require.Equal(t, firstReset, *repo.persistedResetAt)

		// 4) Runtime block in OpenAIGatewayService also preserves the 60s deadline.
		val, ok := gateway.openaiAccountRuntimeBlockUntil.Load(account.ID)
		require.True(t, ok)
		require.WithinDuration(t, firstReset, val.(time.Time), time.Second)

		// 5) Longer explicit Retry-After (120s) extends the cooldown.
		svc.handle429(context.Background(), staleSnapshot, http.Header{"Retry-After": []string{"120"}}, []byte(`{"error":{"message":"rate limit"}}`))
		require.True(t, repo.persistedResetAt.After(firstReset.Add(50*time.Second)))
	})

	t.Run("plain_repository_stub_preserves_account_active_cooldown_and_rearms_expired", func(t *testing.T) {
		repo := &rateLimit429AccountRepoStub{}
		svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)

		activeReset := time.Now().Add(45 * time.Second)
		account := &Account{ID: 102, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, RateLimitResetAt: &activeReset}

		svc.handle429(context.Background(), account, http.Header{"Retry-After": []string{"3"}}, []byte(`{"error":{"message":"rate limit"}}`))
		require.Equal(t, activeReset, repo.lastRateLimitReset)

		// Once expired, a new short explicit Retry-After (3s) takes effect normally.
		expiredReset := time.Now().Add(-10 * time.Second)
		expiredAccount := &Account{ID: 103, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, RateLimitResetAt: &expiredReset}
		now := time.Now()
		svc.handle429(context.Background(), expiredAccount, http.Header{"Retry-After": []string{"3"}}, []byte(`{"error":{"message":"rate limit"}}`))
		require.WithinDuration(t, now.Add(3*time.Second), repo.lastRateLimitReset, time.Second)
	})

	t.Run("longer_retry_after_not_shortened_by_shorter_body_or_window_reset", func(t *testing.T) {
		repo := &rateLimit429AccountRepoStub{}
		svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		account := &Account{ID: 104, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}

		now := time.Now()
		body := []byte(`{"error":{"type":"rate_limit_exceeded","resets_in_seconds":5}}`)
		svc.handle429(context.Background(), account, http.Header{"Retry-After": []string{"50"}}, body)
		require.WithinDuration(t, now.Add(50*time.Second), repo.lastRateLimitReset, time.Second)
	})
}

func TestGeminiAndBedrock429_HonorExplicitRetryAfter(t *testing.T) {
	t.Run("gemini_third_party_429_uses_retry_after_header", func(t *testing.T) {
		repo := &rateLimit429AccountRepoStub{}
		rlSvc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		geminiSvc := &GeminiMessagesCompatService{accountRepo: repo, rateLimitService: rlSvc}
		account := &Account{
			ID:          205,
			Platform:    PlatformGemini,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"base_url": "https://third-party-gemini.example/v1beta", "api_key": "k"},
		}

		now := time.Now()
		geminiSvc.handleGeminiUpstreamError(
			context.Background(),
			account,
			http.StatusTooManyRequests,
			http.Header{"Retry-After": []string{"28"}},
			[]byte(`{"error":{"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`),
		)
		require.Equal(t, 1, repo.rateLimitCalls)
		require.WithinDuration(t, now.Add(28*time.Second), repo.lastRateLimitReset, time.Second)
	})

	t.Run("bedrock_model_429_uses_retry_after_header_and_never_shrinks", func(t *testing.T) {
		repo := &bedrockErrorRepoStub{}
		svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		account := newBedrockErrorTestAccount()

		now := time.Now()
		svc.HandleUpstreamError(
			context.Background(),
			account,
			http.StatusTooManyRequests,
			http.Header{"Retry-After": []string{"35"}},
			[]byte(`{"message":"Too many requests"}`),
			"claude-sonnet-4-5",
		)
		require.Len(t, repo.modelRateLimitCalls, 1)
		firstReset := repo.modelRateLimitCalls[0].resetAt
		require.WithinDuration(t, now.Add(35*time.Second), firstReset, time.Second)

		// Subsequent 429 without Retry-After (5s fallback) must not shrink 35s model cooldown.
		svc.HandleUpstreamError(
			context.Background(),
			account,
			http.StatusTooManyRequests,
			http.Header{},
			[]byte(`{"message":"Too many requests"}`),
			"claude-sonnet-4-5",
		)
		require.Len(t, repo.modelRateLimitCalls, 2)
		require.WithinDuration(t, firstReset, repo.modelRateLimitCalls[1].resetAt, time.Second)
	})
}
