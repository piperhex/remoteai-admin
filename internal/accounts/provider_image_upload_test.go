package accounts

import (
	"os"
	"testing"
)

func TestProviderImageUploadMerge(t *testing.T) {
	legacy := providerOptionsFixture()
	stored, err := mergeProvider(nil, "owner", legacy)
	if err != nil || stored == nil || stored.ImageUploadEnabled != nil {
		t.Fatalf("legacy provider was not unconfigured: %v", err)
	}
	input := providerOptionsFixture()
	input[imageUploadField] = true
	input["fieldModifiedAt"] = object{imageUploadField: testOld}
	enabled, err := mergeProvider(stored, "owner", input)
	if err != nil || enabled == nil || providerDTO(*enabled)[imageUploadField] != true {
		t.Fatalf("first explicit opt-in was lost: %v", err)
	}
	legacy["name"] = "Renamed"
	legacy["fieldModifiedAt"] = object{"name": testNew}
	for _, omitted := range []bool{true, false} {
		if !omitted {
			legacy[imageUploadField] = nil
		}
		renamed, err := mergeProvider(enabled, "owner", legacy)
		if err != nil || renamed == nil || renamed.Name != "Renamed" ||
			providerDTO(*renamed)[imageUploadField] != true ||
			renamed.FieldModifiedAt[imageUploadField] != enabled.FieldModifiedAt[imageUploadField] {
			t.Fatalf("legacy client erased an explicit preference: %v", err)
		}
	}
	input[imageUploadField] = false
	input["fieldModifiedAt"] = object{imageUploadField: testNew}
	disabled, err := mergeProvider(enabled, "owner", input)
	if err != nil || disabled == nil || providerDTO(*disabled)[imageUploadField] != false {
		t.Fatalf("explicit opt-out lost: %v", err)
	}
	input[imageUploadField] = true
	input["fieldModifiedAt"] = object{imageUploadField: testOld}
	stale, err := mergeProvider(disabled, "owner", input)
	if err != nil || stale != nil {
		t.Fatalf("stale preference replaced an opt-out: %v", err)
	}
}

func TestProviderImageUploadDatabaseRoundTrip(t *testing.T) {
	tx := providerOptionsTestDB(t)
	owner := newID()
	if err := tx.Exec(`INSERT INTO users(id,email,"passwordHash") VALUES(?,?,?)`,
		owner, owner+"@example.test", "fixture-only").Error; err != nil {
		t.Fatal(err)
	}
	input := providerOptionsFixture()
	for _, enabled := range []bool{true, false} {
		input[imageUploadField] = enabled
		if !enabled {
			input["fieldModifiedAt"] = object{imageUploadField: testNew}
		}
		if err := saveIncomingProvider(tx, owner, input); err != nil {
			t.Fatal(err)
		}
		var row provider
		if err := tx.Where(`"ownerId" = ?`, owner).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		if providerDTO(row)[imageUploadField] != enabled {
			t.Fatalf("expected image upload %t", enabled)
		}
	}
}

func TestImageUploadPermissionDoesNotFollowAnotherAddress(t *testing.T) {
	from := providerOptionsFixture()
	from[imageUploadField] = true
	enabled, err := mergeProvider(nil, "owner", from)
	if err != nil || enabled == nil {
		t.Fatal("create", err)
	}
	to := providerOptionsFixture()
	to["baseUrl"] = "https://second.example/v1"
	to["fieldModifiedAt"] = object{"baseUrl": testNew}
	moved, err := mergeProvider(enabled, "owner", to)
	if err != nil || moved == nil || providerDTO(*moved)[imageUploadField] != false {
		t.Fatal("legacy change transferred permission", err)
	}
	from["fieldModifiedAt"] = object{imageUploadField: "2099-01-01T00:00:00Z"}
	if changed, err := mergeProvider(moved, "owner", from); err != nil || changed != nil {
		t.Fatal("permission for obsolete URL applied", err)
	}
	to[imageUploadField] = true
	to["fieldModifiedAt"] = object{"baseUrl": testNew, imageUploadField: testNew}
	granted, err := mergeProvider(enabled, "owner", to)
	if err != nil || granted == nil || providerDTO(*granted)[imageUploadField] != true {
		t.Fatal("explicit new destination lost its grant", err)
	}
}

func TestProviderImageUploadUpgradeIsIdempotent(t *testing.T) {
	tx := providerOptionsTestDB(t)
	if err := tx.Exec(`CREATE TEMP TABLE synced_providers (id text PRIMARY KEY) ON COMMIT DROP;
		INSERT INTO synced_providers(id) VALUES('existing')`).Error; err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../../sql/20261223-provider-image-upload.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := tx.Exec(string(sql)).Error; err != nil {
			t.Fatal(err)
		}
	}
	var count int64
	err = tx.Raw(`SELECT count(*) FROM synced_providers WHERE id='existing' AND "imageUploadEnabled" IS NULL`).
		Scan(&count).Error
	if err != nil || count != 1 {
		t.Fatal("upgrade changed a legacy preference", err)
	}
}
