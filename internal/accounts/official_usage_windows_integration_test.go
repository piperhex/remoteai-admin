//go:build integration

package accounts

import (
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

// Simulate an existing installation where one window advanced both end
// timestamps long after the last actual reading of the other window.
func usageWithMissingWindow(t *testing.T, missing quotaWindow) (*service, string, int64) {
	t.Helper()
	db := usageTestDB(t)
	owner := usageTestOwner(t, db)
	s := &service{deps: &platform.Dependencies{DB: db}}
	base := time.Now().Unix()/60*60 - 600
	account := accountUsageReport{AccountID: "official", Quotas: []quotaObservation{
		{Ts: base, Primary: usagePtr(100.0)}, {Ts: base + 60, Primary: usagePtr(94.0)},
	}, Minutes: []usageMinute{{Ts: base, Samples: [][3]float64{{30, 100, 6}}}}}
	if missing == primaryQuota {
		for i := range account.Quotas {
			point := &account.Quotas[i]
			point.Primary, point.Secondary = nil, point.Primary
		}
	}
	report := officialUsageReport{Version: 2, Accounts: []accountUsageReport{account}}
	if err := s.storeUsageReport(t.Context(), owner, "desktop", report); err != nil {
		t.Fatal(err)
	}
	old := base - 60*86400
	if err := storeQuotaDecline(db, declineOptions{owner, "official", missing}, quotaDecline{
		StartTs: old, EndTs: base + 60, StartRemaining: usagePtr(100.0), ConsumedUSD: 500,
	}); err != nil {
		t.Fatal(err)
	}
	// A pending cleanup batch and a different account must not count as current evidence.
	if err := db.Exec(`INSERT INTO official_quota_v2_observations
		(owner_id,account_id,device_id,ts,primary_remaining,secondary_remaining) VALUES
		(?,'official','desktop',?,100,100),(?,'other','desktop',?,100,100)`, owner, old, owner, base).Error; err != nil {
		t.Fatal(err)
	}
	return s, owner, base
}

func TestQuotaSummaryRecoversBeforeNextReport(t *testing.T) {
	s, owner, base := usageWithMissingWindow(t, secondaryQuota)
	total := readUsageTestSummary(t, s, owner, 0)[0]
	if total.Secondary != nil || total.RemainingUSD == nil || *total.RemainingUSD != 94 ||
		total.Primary == nil || total.Primary.CapacityUSD == nil || *total.Primary.CapacityUSD != 100 {
		t.Fatalf("historical secondary blocked a complete primary estimate: %+v", total)
	}
	account := accountUsageReport{AccountID: "official", Minutes: []usageMinute{
		{Ts: base + 60, Samples: [][3]float64{{30, 150, 3}}},
	}}
	report := officialUsageReport{Version: 2, Accounts: []accountUsageReport{account}}
	for range 2 {
		if err := s.storeUsageReport(t.Context(), owner, "desktop", report); err != nil {
			t.Fatal(err)
		}
	}
	total = readUsageTestSummary(t, s, owner, 0)[0]
	if total.Secondary != nil || total.RemainingUSD == nil || *total.RemainingUSD != 141 || total.Tokens != 250 {
		t.Fatalf("minute-only retry changed the estimate: %+v", total)
	}
	var history []struct{ IsCurrent bool }
	if err := s.deps.DB.Raw(`SELECT is_current FROM official_quota_v2_declines
		WHERE owner_id=? AND quota_window='secondary'`, owner).Scan(&history).Error; err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].IsCurrent {
		t.Fatal("the missing window must be retired without deleting its history", history)
	}
}

func TestQuotaReturningWindowStartsFresh(t *testing.T) {
	s, owner, base := usageWithMissingWindow(t, secondaryQuota)
	account := accountUsageReport{AccountID: "official", Quotas: []quotaObservation{
		{Ts: base + 120, Primary: usagePtr(94.0), Secondary: usagePtr(80.0)},
	}}
	report := officialUsageReport{Version: 2, Accounts: []accountUsageReport{account}}
	if err := s.storeUsageReport(t.Context(), owner, "desktop", report); err != nil {
		t.Fatal(err)
	}
	total := readUsageTestSummary(t, s, owner, 0)[0]
	if total.Secondary == nil || total.Secondary.StartTs != base+120 || total.Secondary.ConsumedUSD != 0 ||
		total.Secondary.CapacityUSD != nil || total.RemainingUSD != nil {
		t.Fatalf("a returning window reused a dormant baseline: %+v", total.Secondary)
	}
	report.Accounts[0].Quotas = []quotaObservation{
		{Ts: base + 180, Primary: usagePtr(94.0), Secondary: usagePtr(60.0)},
	}
	report.Accounts[0].Minutes = []usageMinute{{Ts: base + 120, Samples: [][3]float64{{30, 100, 4}}}}
	if err := s.storeUsageReport(t.Context(), owner, "desktop", report); err != nil {
		t.Fatal(err)
	}
	total = readUsageTestSummary(t, s, owner, 0)[0]
	if total.RemainingUSD == nil || *total.RemainingUSD != 12 || total.Secondary == nil ||
		total.Secondary.ConsumedUSD != 4 {
		t.Fatal("the returning secondary must limit the estimate once it declines", total)
	}
}

func TestQuotaSecondarySurvivesMissingPrimary(t *testing.T) {
	s, owner, base := usageWithMissingWindow(t, primaryQuota)
	db := s.deps.DB
	total := readUsageTestSummary(t, s, owner, 0)[0]
	if total.Primary != nil || total.Secondary == nil || total.RemainingUSD == nil || *total.RemainingUSD != 94 {
		t.Fatal("the two windows must expire independently", total)
	}
	// A recent, temporarily missing primary must still block the same calculation.
	if err := db.Exec(`INSERT INTO official_quota_v2_observations
		(owner_id,account_id,device_id,ts,primary_remaining) VALUES (?,'official','laptop',?,40)`,
		owner, base-60).Error; err != nil {
		t.Fatal(err)
	}
	if total := readUsageTestSummary(t, s, owner, 0)[0]; total.Primary == nil || total.RemainingUSD != nil {
		t.Fatal("the other device's recent primary reading was ignored", total)
	}
}

func TestQuotaWindowExpiresOnlyAfterLastReadingLeavesRetention(t *testing.T) {
	s, owner, base := usageWithMissingWindow(t, secondaryQuota)
	now := base + 120
	cutoff := now - quotaObservationRetentionSeconds
	db := s.deps.DB
	if err := db.Exec(`INSERT INTO official_quota_v2_observations
		(owner_id,account_id,device_id,ts,secondary_remaining) VALUES
		(?,'official','desktop',?,60),(?,'official','laptop',?,50)`, owner, cutoff, owner, cutoff).Error; err != nil {
		t.Fatal(err)
	}
	read := func(at int64) officialAccountTotal {
		t.Helper()
		value, err := readOfficialUsageSummary(db, owner, 0, at)
		if err != nil {
			t.Fatal(err)
		}
		return value.(object)["accounts"].([]officialAccountTotal)[0]
	}
	if total := read(now); total.Secondary == nil || total.RemainingUSD != nil {
		t.Fatal("conflicts on the inclusive cutoff must still prevent overestimates", total)
	}
	if total := read(now + 1); total.Secondary != nil || total.RemainingUSD == nil || *total.RemainingUSD != 94 {
		t.Fatal("an expired conflict still hid the current estimate", total)
	}
}
