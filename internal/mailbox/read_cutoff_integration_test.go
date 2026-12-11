//go:build integration

package mailbox

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestPostgresMailboxReadCutoffIsMonotonicAndAccountScoped(t *testing.T) {
	s := databaseFixture(t)
	ctx := context.Background()
	owner := uuid.NewString()
	if err := s.deps.DB.Exec("INSERT INTO users(id) VALUES(?)", owner).Error; err != nil {
		t.Fatal(err)
	}
	create := func(email string) account {
		t.Helper()
		a, err := s.saveAccount(ctx, account{OwnerID: owner, Provider: "qq", Email: email},
			mailCredential{method: appPassword, secret: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	target, other := create("one@qq.com"), create("two@qq.com")
	at := time.Now().UTC().Truncate(time.Microsecond)
	for _, cut := range []readCutoff{{at, "3.12"}, {at.Add(-time.Second), "3.10"}, {at.Add(time.Second), "3.11"}} {
		err := s.deps.DB.Transaction(func(tx *gorm.DB) error {
			return s.saveReadCutoff(tx, target, sourceTag(target.ID), cut)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []account{target, other} {
		fresh, err := s.lookup(ctx, owner, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		cut := fresh.cutoff(a.ID)
		if a.ID == target.ID && (cut.cursor != "3.12" || !cut.before.Equal(at)) {
			t.Fatal(cut)
		}
		if a.ID == other.ID && !cut.before.IsZero() {
			t.Fatal(cut)
		}
		if !fresh.cutoff(a.ID + "/different-server").before.IsZero() {
			t.Fatal("rebind inherited old cutoff")
		}
	}
}
