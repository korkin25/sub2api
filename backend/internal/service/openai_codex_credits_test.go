//go:build unit

package service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// codexExhausted7dHeaders reproduces a Codex 429 whose 7d window is spent
// while the 5h window still has room.
func codexExhausted7dHeaders() http.Header {
	headers := http.Header{}
	headers.Set("x-codex-primary-used-percent", "100")
	headers.Set("x-codex-primary-reset-after-seconds", "378342")
	headers.Set("x-codex-primary-window-minutes", "10080")
	headers.Set("x-codex-secondary-used-percent", "20")
	headers.Set("x-codex-secondary-reset-after-seconds", "3600")
	headers.Set("x-codex-secondary-window-minutes", "300")
	return headers
}

func withCodexCreditsHeaders(headers http.Header, hasCredits, unlimited, balance string) http.Header {
	headers.Set("x-codex-credits-has-credits", hasCredits)
	if unlimited != "" {
		headers.Set("x-codex-credits-unlimited", unlimited)
	}
	if balance != "" {
		headers.Set("x-codex-credits-balance", balance)
	}
	return headers
}

func codexCreditsSnapshotExtra(fetchedAt time.Time, hasCredits bool, balance string) map[string]any {
	return map[string]any{
		openaiQuotaCreditsKey: map[string]any{
			"credits":    map[string]any{"has_credits": hasCredits, "unlimited": false, "balance": balance},
			"fetched_at": float64(fetchedAt.Unix()),
		},
	}
}

func TestParseCodexCreditsHeaders(t *testing.T) {
	require.Nil(t, parseCodexCreditsHeaders(nil))
	require.Nil(t, parseCodexCreditsHeaders(http.Header{}))
	require.Nil(t, parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "maybe", "", "")))

	credits := parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "True", "False", "60709.7670150000"))
	require.NotNil(t, credits)
	require.True(t, credits.HasCredits)
	require.False(t, credits.Unlimited)
	require.NotNil(t, credits.Balance)
	require.Equal(t, "60709.7670150000", *credits.Balance)
	require.True(t, openAICreditsSpendable(credits))

	require.False(t, openAICreditsSpendable(parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "False", "False", "0"))))
	require.False(t, openAICreditsSpendable(parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "True", "False", "0"))))
	require.True(t, openAICreditsSpendable(parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "True", "True", "0"))))
	require.True(t, openAICreditsSpendable(parseCodexCreditsHeaders(withCodexCreditsHeaders(http.Header{}, "true", "", ""))))
}

func TestOpenAICodexCreditsAvailableFor429(t *testing.T) {
	now := time.Now()
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	require.True(t, openAICodexCreditsAvailableFor429(account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "2997.39"), now))
	require.False(t, openAICodexCreditsAvailableFor429(account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "False", "False", "0"), now))
	require.False(t, openAICodexCreditsAvailableFor429(account, codexExhausted7dHeaders(), now), "no headers and no snapshot")

	account.Extra = codexCreditsSnapshotExtra(now.Add(-time.Hour), true, "100")
	require.True(t, openAICodexCreditsAvailableFor429(account, codexExhausted7dHeaders(), now), "fresh snapshot stands in for missing headers")
	require.False(t, openAICodexCreditsAvailableFor429(account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "False", "", ""), now), "headers on the 429 override the snapshot")

	account.Extra = codexCreditsSnapshotExtra(now.Add(-openAICodexCredits429SnapshotMaxAge-time.Minute), true, "100")
	require.False(t, openAICodexCreditsAvailableFor429(account, codexExhausted7dHeaders(), now), "stale snapshot keeps the window freeze")

	apiKey := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	require.False(t, openAICodexCreditsAvailableFor429(apiKey, withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "", "10"), now))
	parentID := int64(1)
	shadow := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID}
	require.False(t, openAICodexCreditsAvailableFor429(shadow, withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "", "10"), now))
}

func TestOpenAI429FastPath_CodexCreditsKeepExhaustedWindowAccountSchedulable(t *testing.T) {
	repo := &oauth429RateLimitRepo{}
	rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc := &OpenAIGatewayService{rateLimitService: rateLimits}
	rateLimits.SetAccountRuntimeBlocker(svc)
	account := &Account{ID: 4231, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	headers := withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "60709.7670150000")

	shouldDisable := svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`))

	require.False(t, shouldDisable)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(account), "credits keep the account in the same-account retry window")
	require.Zero(t, repo.setRateLimitedCalls, "no window freeze while credits pay for requests")
	require.True(t, svc.ShouldRetryOpenAIOAuth429(account, headers, nil))
}

func TestOpenAI429FastPath_CodexCreditsUseShortCooldownAfterRetryWindow(t *testing.T) {
	repo := &oauth429RateLimitRepo{}
	rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc := &OpenAIGatewayService{rateLimitService: rateLimits}
	rateLimits.SetAccountRuntimeBlocker(svc)
	account := &Account{ID: 4232, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	svc.openaiOAuth429RetryStartedAt.Store(account.ID, time.Now().Add(-openAIOAuth429RetryWindow-time.Second))
	headers := withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "60709.7670150000")

	svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, []byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded"}}`))

	require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.Equal(t, 1, repo.setRateLimitedCalls)
	require.Less(t, time.Until(repo.lastRateLimitedUntil), time.Hour, "the configurable 429 cooldown, not the 7d window reset")
}

func TestOpenAI429FastPath_ExhaustedCreditsStillFreezeUntilWindowReset(t *testing.T) {
	repo := &oauth429RateLimitRepo{}
	rateLimits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	svc := &OpenAIGatewayService{rateLimitService: rateLimits}
	rateLimits.SetAccountRuntimeBlocker(svc)
	account := &Account{ID: 4233, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	headers := withCodexCreditsHeaders(codexExhausted7dHeaders(), "False", "False", "0")

	svc.handleOpenAIAccountUpstreamError(context.Background(), account, http.StatusTooManyRequests, headers, []byte(`{"error":{"type":"usage_limit_reached"}}`))

	require.True(t, svc.isOpenAIAccountRuntimeBlocked(account))
	require.Equal(t, 1, repo.setRateLimitedCalls)
	require.Greater(t, time.Until(repo.lastRateLimitedUntil), 4*24*time.Hour)
}

func TestHandle429_CodexCreditsSkipBodyResetFreeze(t *testing.T) {
	repo := &rateLimit429AccountRepoStub{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	now := time.Now()
	account := &Account{ID: 4234, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: codexCreditsSnapshotExtra(now.Add(-time.Minute), true, "500")}
	body := []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":378342}}`)

	svc.handle429(context.Background(), account, http.Header{}, body)

	require.Equal(t, 1, repo.rateLimitCalls)
	require.Less(t, time.Until(repo.lastRateLimitReset), time.Hour, "credits turn the body reset into the short cooldown")

	repo = &rateLimit429AccountRepoStub{}
	svc = NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account.Extra = codexCreditsSnapshotExtra(now.Add(-time.Minute), false, "0")
	svc.handle429(context.Background(), account, http.Header{}, body)

	require.Equal(t, 1, repo.rateLimitCalls)
	require.Greater(t, time.Until(repo.lastRateLimitReset), 4*24*time.Hour, "without credits the window reset still applies")
}

func TestShouldAutoPauseOpenAIAccountByQuota_CodexCreditsLiftPause(t *testing.T) {
	now := time.Now().UTC()
	quotaExtra := func() map[string]any {
		return map[string]any{
			"auto_pause_7d_threshold": 0.95,
			"codex_7d_used_percent":   100.0,
			"codex_usage_updated_at":  now.Format(time.RFC3339),
			"codex_7d_reset_at":       now.Add(96 * time.Hour).Format(time.RFC3339),
		}
	}

	t.Run("no credits snapshot pauses", func(t *testing.T) {
		account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: quotaExtra()}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
		require.Equal(t, "7d", decision.window)
	})

	t.Run("spendable credits keep the account schedulable", func(t *testing.T) {
		extra := quotaExtra()
		extra[openaiQuotaCreditsKey] = openAICreditsSnapshot{Credits: &OpenAICredits{HasCredits: true, Balance: stringPtrForCreditsTest("60709.7670150000")}, FetchedAt: now.Add(-72 * time.Hour).Unix()}
		account := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.False(t, paused)
	})

	t.Run("spent credits pause", func(t *testing.T) {
		extra := quotaExtra()
		for key, value := range codexCreditsSnapshotExtra(now, false, "0") {
			extra[key] = value
		}
		account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
	})

	t.Run("credits also lift the reset-credit wait", func(t *testing.T) {
		autoResetExtra := func() map[string]any {
			extra := quotaExtra()
			extra[OpenAIAutoResetCreditEnabledExtraKey] = true
			extra[OpenAIAutoResetCredit7dThresholdExtraKey] = 1.0
			extra[OpenAIAutoResetCredit5hThresholdExtraKey] = 1.0
			return extra
		}
		control := &Account{ID: 40, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: autoResetExtra()}
		paused, decision := shouldAutoPauseOpenAIAccountByQuota(context.Background(), control)
		require.True(t, paused, "without credits the fixture waits for a reset credit")
		require.Equal(t, "quota_auto_reset_pending_7d", decision.reason)

		extra := autoResetExtra()
		for key, value := range codexCreditsSnapshotExtra(now, true, "10") {
			extra[key] = value
		}
		account := &Account{ID: 4, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ = shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.False(t, paused)
	})

	t.Run("unknown credits from usage without a credits object pause", func(t *testing.T) {
		extra := quotaExtra()
		extra[openaiQuotaCreditsKey] = map[string]any{"credits": nil, "fetched_at": float64(now.Unix())}
		account := &Account{ID: 5, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Extra: extra}
		paused, _ := shouldAutoPauseOpenAIAccountByQuota(context.Background(), account)
		require.True(t, paused)
	})

	t.Run("shadow accounts ignore credits", func(t *testing.T) {
		extra := quotaExtra()
		for key, value := range codexCreditsSnapshotExtra(now, true, "10") {
			extra[key] = value
		}
		parentID := int64(1)
		shadow := &Account{ID: 6, Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parentID, Extra: extra}
		require.False(t, openAICodexCreditsSpendableForScheduling(shadow))
		apiKey := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: extra}
		require.False(t, openAICodexCreditsSpendableForScheduling(apiKey))
	})
}

func TestEvaluateAccountSchedulingThreshold_CodexCreditsLiftOpenAIThreshold(t *testing.T) {
	now := time.Now().UTC()
	extra := map[string]any{
		"codex_7d_used_percent":  100.0,
		"codex_usage_updated_at": now.Format(time.RFC3339),
		"codex_7d_reset_at":      now.Add(96 * time.Hour).Format(time.RFC3339),
	}
	thresholds := map[string]int{PlatformOpenAI: 90}
	account := &Account{ID: 8, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Extra: extra}
	require.True(t, EvaluateAccountSchedulingThreshold(account, thresholds, now).ShouldPause, "control: the threshold pauses without credits")

	withCredits := map[string]any{}
	for key, value := range extra {
		withCredits[key] = value
	}
	for key, value := range codexCreditsSnapshotExtra(now, true, "60547.9") {
		withCredits[key] = value
	}
	account.Extra = withCredits
	require.False(t, EvaluateAccountSchedulingThreshold(account, thresholds, now).ShouldPause)
}

type codexCreditsTestRepo struct {
	mockAccountRepoForGemini
	rateLimitCalls  int
	clearErrorCalls int
	extraUpdates    []map[string]any
}

func (r *codexCreditsTestRepo) ClearError(_ context.Context, _ int64) error {
	r.clearErrorCalls++
	return nil
}

func (r *codexCreditsTestRepo) SetRateLimited(_ context.Context, _ int64, _ time.Time) error {
	r.rateLimitCalls++
	return nil
}

func (r *codexCreditsTestRepo) UpdateExtra(_ context.Context, _ int64, updates map[string]any) error {
	r.extraUpdates = append(r.extraUpdates, updates)
	return nil
}

func TestAccountTestReconcile429_CodexCreditsSkipWindowFreeze(t *testing.T) {
	repo := &codexCreditsTestRepo{}
	svc := &AccountTestService{accountRepo: repo}
	account := &Account{ID: 9, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive}

	svc.reconcileOpenAI429State(context.Background(), account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "60547.9"), nil)
	require.Zero(t, repo.rateLimitCalls)
	require.Nil(t, account.RateLimitResetAt)

	svc.reconcileOpenAI429State(context.Background(), account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "False", "False", "0"), nil)
	require.Equal(t, 1, repo.rateLimitCalls)
	require.NotNil(t, account.RateLimitResetAt)

	errored := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusError, ErrorMessage: "stale"}
	svc.reconcileOpenAI429State(context.Background(), errored, withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "10"), nil)
	require.Equal(t, 1, repo.rateLimitCalls, "credits: still no window freeze")
	require.Equal(t, 1, repo.clearErrorCalls, "the 429 proves the credentials work")
	require.Equal(t, StatusActive, errored.Status)
}

func TestHandle429_StoresSpentCreditsSnapshot(t *testing.T) {
	repo := &codexCreditsTestRepo{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeOAuth}

	svc.handle429(context.Background(), account, withCodexCreditsHeaders(codexExhausted7dHeaders(), "False", "False", "0"), nil)

	require.Equal(t, 1, repo.rateLimitCalls)
	var stored *openAICreditsSnapshot
	for _, updates := range repo.extraUpdates {
		if value, ok := updates[openaiQuotaCreditsKey].(openAICreditsSnapshot); ok {
			stored = &value
		}
	}
	require.NotNil(t, stored, "the 429 headers replace the stored credits snapshot")
	require.False(t, openAICreditsSpendable(stored.Credits))
}

func TestOpenAICodexCreditsSnapshotFromExtra_Shapes(t *testing.T) {
	now := time.Now()
	fromMap := openAICodexCreditsSnapshotFromExtra(codexCreditsSnapshotExtra(now, true, "12.5"))
	require.NotNil(t, fromMap)
	require.Equal(t, now.Unix(), fromMap.FetchedAt)
	require.True(t, openAICreditsSpendable(fromMap.Credits))

	balance := "0"
	typed := openAICodexCreditsSnapshotFromExtra(map[string]any{openaiQuotaCreditsKey: openAICreditsSnapshot{Credits: &OpenAICredits{HasCredits: true, Balance: &balance}, FetchedAt: now.Unix()}})
	require.NotNil(t, typed)
	require.False(t, openAICreditsSpendable(typed.Credits))

	require.Nil(t, openAICodexCreditsSnapshotFromExtra(map[string]any{}))
	malformed := openAICodexCreditsSnapshotFromExtra(map[string]any{openaiQuotaCreditsKey: map[string]any{"credits": map[string]any{"has_credits": "yes"}}})
	require.NotNil(t, malformed)
	require.False(t, openAICreditsSpendable(malformed.Credits))
}

func TestBuildCodexUsageExtraUpdates_StoresCodexCreditsFromHeaders(t *testing.T) {
	headers := withCodexCreditsHeaders(codexExhausted7dHeaders(), "True", "False", "60547.9001850000")
	snapshot := ParseCodexRateLimitHeaders(headers)
	require.NotNil(t, snapshot)
	require.NotNil(t, snapshot.Credits)

	updates := buildCodexUsageExtraUpdates(snapshot, time.Now())
	stored, ok := updates[openaiQuotaCreditsKey].(openAICreditsSnapshot)
	require.True(t, ok)
	require.NotNil(t, stored.Credits)
	require.True(t, stored.Credits.HasCredits)
	require.Equal(t, "60547.9001850000", *stored.Credits.Balance)
	require.WithinDuration(t, time.Now(), time.Unix(stored.FetchedAt, 0), 5*time.Second)

	withoutCredits := buildCodexUsageExtraUpdates(ParseCodexRateLimitHeaders(codexExhausted7dHeaders()), time.Now())
	_, has := withoutCredits[openaiQuotaCreditsKey]
	require.False(t, has, "responses without credits headers leave the stored snapshot alone")
	require.Nil(t, ParseCodexRateLimitHeaders(withCodexCreditsHeaders(http.Header{}, "True", "", "1")), "credits alone are not a usage observation")
}

func stringPtrForCreditsTest(value string) *string {
	return &value
}
