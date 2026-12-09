package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Codex credits are the spendable balance of a ChatGPT account. They are
// separate from rate-limit reset credits. After the plan's 5h or 7d window is
// exhausted, upstream keeps serving Codex requests and charges them to the
// credits; every Codex response reports the state in x-codex-credits-* headers
// (the header schema of codex-rs rate_limits.rs) and /wham/usage reports it in
// its "credits" object.
//
// An exhausted window therefore does not make such an account unusable. These
// helpers let quota auto-pause and 429 handling tell the two cases apart.
const (
	codexCreditsHasCreditsHeader = "x-codex-credits-has-credits"
	codexCreditsUnlimitedHeader  = "x-codex-credits-unlimited"
	codexCreditsBalanceHeader    = "x-codex-credits-balance"

	// openAICodexCredits429SnapshotMaxAge bounds the age of a stored credits
	// snapshot that may turn a window-exhaustion 429 without credits headers
	// into a transient one. Older evidence keeps the window freeze. It matches
	// the age after which a usage snapshot stops driving the auto-pause.
	openAICodexCredits429SnapshotMaxAge = openAICodexAutoPauseStaleAfter
)

// parseCodexCreditsHeaders returns nil when the response carries no usable
// x-codex-credits-has-credits header.
func parseCodexCreditsHeaders(headers http.Header) *OpenAICredits {
	if headers == nil {
		return nil
	}
	hasCredits, err := strconv.ParseBool(strings.TrimSpace(headers.Get(codexCreditsHasCreditsHeader)))
	if err != nil {
		return nil
	}
	credits := &OpenAICredits{HasCredits: hasCredits}
	if unlimited, err := strconv.ParseBool(strings.TrimSpace(headers.Get(codexCreditsUnlimitedHeader))); err == nil {
		credits.Unlimited = unlimited
	}
	if balance := strings.TrimSpace(headers.Get(codexCreditsBalanceHeader)); balance != "" {
		credits.Balance = &balance
	}
	return credits
}

// openAICreditsSpendable reports whether upstream would charge a request to
// the credits. has_credits is upstream's own verdict; a present balance that
// is not positive overrides it.
func openAICreditsSpendable(credits *OpenAICredits) bool {
	if credits == nil || !credits.HasCredits {
		return false
	}
	if credits.Unlimited || credits.Balance == nil {
		return true
	}
	balance, err := strconv.ParseFloat(strings.TrimSpace(*credits.Balance), 64)
	if err != nil {
		return true
	}
	return balance > 0
}

// openAICodexCreditsSnapshotFromExtra decodes codex_credits_snapshot, which
// is stored either as the typed snapshot or as decoded JSON. It runs for every
// OAuth candidate during scheduling, so decoded JSON is read field by field.
func openAICodexCreditsSnapshotFromExtra(extra map[string]any) *openAICreditsSnapshot {
	if len(extra) == 0 {
		return nil
	}
	raw, ok := extra[openaiQuotaCreditsKey]
	if !ok || raw == nil {
		return nil
	}
	switch value := raw.(type) {
	case openAICreditsSnapshot:
		return &value
	case *openAICreditsSnapshot:
		return value
	case map[string]any:
		return openAICodexCreditsSnapshotFromMap(value)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var snapshot openAICreditsSnapshot
	if err := json.Unmarshal(encoded, &snapshot); err != nil {
		return nil
	}
	return &snapshot
}

func openAICodexCreditsSnapshotFromMap(value map[string]any) *openAICreditsSnapshot {
	snapshot := &openAICreditsSnapshot{FetchedAt: int64(parseExtraFloat64(value["fetched_at"]))}
	credits, ok := value["credits"].(map[string]any)
	if !ok {
		return snapshot
	}
	hasCredits, ok := credits["has_credits"].(bool)
	if !ok {
		return snapshot
	}
	unlimited, _ := credits["unlimited"].(bool)
	snapshot.Credits = &OpenAICredits{HasCredits: hasCredits, Unlimited: unlimited}
	if balance, ok := credits["balance"].(string); ok {
		snapshot.Credits.Balance = &balance
	}
	return snapshot
}

func openAICodexCreditsApply(account *Account) bool {
	return account.IsOpenAIOAuthLike() && !account.IsShadow()
}

// openAICodexCreditsSpendableForScheduling reports whether the account's last
// known credits state lets it keep serving past an exhausted plan window.
// The snapshot has no age bound: an account that is not scheduled is not
// observed, and a request on exhausted credits comes back as a 429 whose
// headers replace the snapshot.
func openAICodexCreditsSpendableForScheduling(account *Account) bool {
	if !openAICodexCreditsApply(account) {
		return false
	}
	snapshot := openAICodexCreditsSnapshotFromExtra(account.Extra)
	if snapshot == nil {
		return false
	}
	return openAICreditsSpendable(snapshot.Credits)
}

// openAICodexCreditsAvailableFor429 reports whether a 429 for this account
// should not be read as window exhaustion because credits still pay for
// requests. Credits headers on the 429 itself decide; without them a fresh
// stored snapshot does.
func openAICodexCreditsAvailableFor429(account *Account, headers http.Header, now time.Time) bool {
	if !openAICodexCreditsApply(account) {
		return false
	}
	if credits := parseCodexCreditsHeaders(headers); credits != nil {
		return openAICreditsSpendable(credits)
	}
	snapshot := openAICodexCreditsSnapshotFromExtra(account.Extra)
	if snapshot == nil || snapshot.FetchedAt <= 0 {
		return false
	}
	if now.Sub(time.Unix(snapshot.FetchedAt, 0)) > openAICodexCredits429SnapshotMaxAge {
		return false
	}
	return openAICreditsSpendable(snapshot.Credits)
}

// classifyOpenAIOAuth429ForAccount is classifyOpenAIOAuth429 for a known
// account: while the account has spendable credits, a 429 that reports an
// exhausted window is a request-level limit, not a reason to park the account
// until the window resets.
func classifyOpenAIOAuth429ForAccount(account *Account, headers http.Header, responseBody []byte) (openAIOAuth429Disposition, *time.Time) {
	disposition, resetAt := classifyOpenAIOAuth429(headers, responseBody)
	if disposition != openAIOAuth429Transient && openAICodexCreditsAvailableFor429(account, headers, time.Now()) {
		return openAIOAuth429Transient, nil
	}
	return disposition, resetAt
}
