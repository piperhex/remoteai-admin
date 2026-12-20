//go:build integration

package accounts

import (
	"testing"
	"time"

	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestQuotaRetentionPreservesUsageAndActiveDeclines(t *testing.T) {
	db := usageTestDB(t)
	owner := usageTestOwner(t, db)
	s := &service{deps: &platform.Dependencies{DB: db}}
	// Use a non-minute boundary so rounding raw observations down would fail.
	now := time.Now().Unix()/60*60 - 60 + 17
	cutoff := now - 7*86400
	minuteCutoff := (now - 53*7*86400) / 60 * 60
	send := func(at int64, device string, quotas []quotaObservation, minutes ...usageMinute) {
		t.Helper()
		if err := s.storeUsageReport(t.Context(), owner, device, officialUsageReport{Version: 2}); err != nil {
			t.Fatal(err)
		}
		account := accountUsageReport{AccountID: "official", Quotas: quotas, Minutes: minutes}
		if err := storeAccountUsage(db, reportAccountOptions{Owner: owner, Device: device,
			Account: account, Now: at, DeleteLimit: quotaDeleteBatch}); err != nil {
			t.Fatal(err)
		}
	}
	point := func(ts int64, primary, secondary float64) quotaObservation {
		return quotaObservation{Ts: ts, Primary: &primary, Secondary: &secondary}
	}
	minute := func(ts int64, cost float64) usageMinute {
		return usageMinute{Ts: ts, Samples: [][3]float64{{30, 10, cost}}}
	}
	// The previous report had a valid observation one second before today's cutoff.
	send(now-60, "desktop", []quotaObservation{point(cutoff-1, 100, 90), point(cutoff, 80, 80)},
		minute(minuteCutoff-60, 100), minute(minuteCutoff, 30), minute(cutoff-17, 4))
	for range 2 {
		send(now, "laptop", []quotaObservation{point(cutoff-1, 5, 5), point(now-30, 70, 60)},
			minute(cutoff-77, 12), minute(now-77, 2))
	}
	var times []int64
	if err := db.Table("official_quota_v2_observations").Where("owner_id=?", owner).
		Order("ts").Pluck("ts", &times).Error; err != nil {
		t.Fatal(err)
	}
	if len(times) != 2 || times[0] != cutoff || times[1] != now-30 {
		t.Fatal("expired observations survived or the inclusive cutoff was lost", times)
	}
	total := readUsageTestSummary(t, s, owner, 0)[0]
	if total.Tokens != 40 || total.CostUSD != 48 || len(total.Devices) != 2 {
		t.Fatalf("minute history or retry accounting changed: %+v", total)
	}
	for _, phase := range []*quotaEstimate{total.Primary, total.Secondary} {
		if phase == nil || phase.StartTs != cutoff-1 || phase.DeclinePercent != 30 ||
			phase.ConsumedUSD != 6 || phase.CapacityUSD == nil || *phase.CapacityUSD != 20 {
			t.Fatalf("lost the ongoing decline across the cutoff: %+v", phase)
		}
	}
	// A weekly rebound starts a fresh baseline independently of the primary window.
	send(now, "desktop", []quotaObservation{point(now, 65, 100)})
	total = readUsageTestSummary(t, s, owner, 0)[0]
	if total.Primary.StartTs != cutoff-1 || total.Secondary.StartTs != now ||
		total.Secondary.ConsumedUSD != 0 || total.Secondary.CapacityUSD != nil {
		t.Fatalf("weekly rebound reused the previous phase: %+v / %+v", total.Primary, total.Secondary)
	}
}

func TestQuotaRetentionIgnoresBacklogOnReports(t *testing.T) {
	db := usageTestDB(t)
	owner := usageTestOwner(t, db)
	s := &service{deps: &platform.Dependencies{DB: db}}
	now := time.Now().Unix() - 60
	old := now - 8*86400
	if err := db.Exec(`INSERT INTO official_quota_v2_observations(owner_id,account_id,device_id,ts,primary_remaining)
		SELECT ?,'active','desktop',?::bigint-i,100 FROM generate_series(1,?) i`, owner, old, quotaDeleteBatch+10).Error; err != nil {
		t.Fatal(err)
	}
	report := officialUsageReport{Version: 2, Accounts: []accountUsageReport{
		{AccountID: "active", Quotas: []quotaObservation{{Ts: now, Primary: usagePtr(70.0)}}},
		{AccountID: "offline", Quotas: []quotaObservation{{Ts: old, Primary: usagePtr(90.0)}},
			Minutes: []usageMinute{{Ts: old / 60 * 60, Samples: [][3]float64{{1, 5, 2}}}}},
	}}
	if err := s.storeUsageReport(t.Context(), owner, "desktop", report); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := db.Table("official_quota_v2_observations").Where("owner_id=? AND ts<=?", owner, old).
		Count(&left).Error; err != nil || left == 0 {
		t.Fatalf("report did not leave a bounded backlog: %d, %v", left, err)
	}
	phases, err := readCurrentDeclines(db, owner, "", now)
	if err != nil || len(phases) != 1 || phases[0].Phase.StartTs != now || phases[0].Phase.DeclinePercent != 0 {
		t.Fatalf("expired observations entered the estimate: %+v, %v", phases, err)
	}
	if err := pruneQuotaHistory(t.Context(), db, now); err != nil {
		t.Fatal(err)
	}
	totals := readUsageTestSummary(t, s, owner, 0)
	if len(totals) != 2 || totals[0].AccountID != "offline" || totals[0].Tokens != 5 ||
		totals[0].CostUSD != 2 || totals[0].Primary != nil || totals[1].Primary == nil {
		t.Fatalf("cleanup affected a summary or a valid late minute: %+v", totals)
	}
}

func TestQuotaRetentionSweepsOfflineAccountsInBatches(t *testing.T) {
	db := usageTestDB(t)
	owner, other := usageTestOwner(t, db), usageTestOwner(t, db)
	now := time.Now().Unix()
	cutoff := now - 7*86400
	// Cross both the account page and the per-account deletion limit.
	for _, id := range []string{owner, other} {
		if err := db.Exec(`INSERT INTO official_usage_v2_accounts(owner_id,account_id,label)
			SELECT ?,i::text,'offline' FROM generate_series(1,65) i`, id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO official_quota_v2_observations(owner_id,account_id,device_id,ts)
			SELECT owner_id,account_id,'offline',?::bigint-i FROM official_usage_v2_accounts
			CROSS JOIN generate_series(0,1) i WHERE owner_id=?`, cutoff, id).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO official_quota_v2_observations(owner_id,account_id,device_id,ts)
		SELECT ?,'1','desktop',?::bigint-i FROM generate_series(1,?) i`, owner, cutoff, 2*quotaDeleteBatch).Error; err != nil {
		t.Fatal(err)
	}
	n, err := deleteExpiredQuotaBatch(db, owner, "1", cutoff, quotaDeleteBatch)
	if err != nil || n != quotaDeleteBatch {
		t.Fatalf("expected one bounded batch, got %d, %v", n, err)
	}
	for range 2 {
		if err := pruneQuotaHistory(t.Context(), db, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{owner, other} {
		var counts struct{ Total, AtCutoff int }
		if err := db.Raw(`SELECT count(*) AS total, count(*) FILTER (WHERE ts=?) AS at_cutoff
			FROM official_quota_v2_observations WHERE owner_id=?`, cutoff, id).Scan(&counts).Error; err != nil {
			t.Fatal(err)
		}
		if counts.Total != 65 || counts.AtCutoff != 65 {
			t.Fatal("sweep left expired records or removed recent ones", counts)
		}
	}
}
