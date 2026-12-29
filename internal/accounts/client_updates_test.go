package accounts

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"github.com/piperhex/remoteai-admin/internal/readcache/testfixture"
)

func TestClientUpdateViewsBatchSelectionsAndProtectPrivateFields(t *testing.T) {
	store := testfixture.Open(t)
	if err := store.DB.AutoMigrate(&account{}, &systemAccount{}, &binding{}); err != nil {
		t.Fatal(err)
	}
	if err := store.DB.Exec(`CREATE TABLE remote_devices ("ownerId" uuid, "deviceId" uuid, "activeAccountId" text)`).Error; err != nil {
		t.Fatal(err)
	}
	first, second, owner, id := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if err := store.DB.Exec(`INSERT INTO remote_devices VALUES (?, ?, ?), (?, ?, ?)`, owner, first, id, uuid.NewString(), second, id).Error; err != nil {
		t.Fatal(err)
	}
	row := account{ID: uuid.NewString(), OwnerID: owner, AccountID: id, Email: "client@example.test",
		LastModifiedAt: time.Now(), Auth: object{"tokens": object{"access_token": "fixture"}},
		PrivateDetails: object{"alias": "private"}}
	if err := store.DB.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	views := []platform.AccountView{{Topic: "web-accounts"}, {Topic: "native-accounts"},
		{Topic: "accounts", DeviceID: strings.ToUpper(first)}, {Topic: "accounts", DeviceID: second}}
	s := &service{deps: &platform.Dependencies{DB: store.DB, Redis: store.Redis}}
	store.Queries.Count.Store(0)
	result, err := s.readUpdates(t.Context(), &platform.Principal{ID: owner}, views)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Queries.Count.Load(); got != 3 {
		t.Fatalf("sent %d SQL queries, want 3 for all projections", got)
	}
	record := func(index int) object { return result[views[index]].(object)["accounts"].([]object)[0] }
	web, mobile, local, other := record(0), record(1), record(2), record(3)
	if has(web, "auth") || has(web, "privateDetails") || has(web, "codexAccessToken") || has(web, "metadataEditable") ||
		has(mobile, "auth") || mobile["codexAccessToken"] != "fixture" || !has(local, "auth") ||
		!has(local, "privateDetails") || local["metadataEditable"] != true || local["active"] != true || other["active"] != false {
		t.Fatal("projection or device selection leaked between viewers")
	}
}

func TestNextQuotaChangeStopsIdleQueriesAndHandlesBoundaries(t *testing.T) {
	const current = 1_900_000_000
	if nextQuotaChange(current, false, nil) != 0 || nextQuotaChange(current, true, nil) != time.Minute {
		t.Fatal("idle and active usage windows should have different schedules")
	}
	reset := int64(current + 7)
	phases := []storedQuotaDecline{{Phase: quotaDecline{ResetAt: &reset, StartTs: current - quotaObservationRetentionSeconds + 19, EndTs: current}}}
	if nextQuotaChange(current, true, phases) != 7*time.Second || nextQuotaChange(current+7, false, phases) != 13*time.Second {
		t.Fatal("reset or retention boundary did not wake the feed at the expected time")
	}
	if nextQuotaChange(current+quotaObservationRetentionSeconds+1, false, phases) != 0 {
		t.Fatal("expired observations kept the feed active")
	}
}
