package browserdata

import (
	"reflect"
	"testing"
	"time"
)

func TestHistoryRetentionUsesVisitTimeOnly(t *testing.T) {
	now := time.Now().UnixMilli()
	cutoff := now - (72 * time.Hour).Milliseconds()
	boundary := Entry{Kind: "visit", At: cutoff}
	recent := Entry{Kind: "visit", At: now}
	password := Entry{Kind: "password", At: 1}
	vault := Entry{Kind: "vault"}
	row := record{Entries: []Entry{{Kind: "visit", At: cutoff - 1}, boundary, recent, password, vault,
		{Kind: "visit", At: now + 1}}}
	if !row.retainHistory(now) || !reflect.DeepEqual(row.Entries, []Entry{boundary, recent, password, vault}) ||
		row.HistoryExpiresAt == nil || *row.HistoryExpiresAt != now+1 {
		t.Fatal("incorrect retained records or expiry", row)
	}
	if !row.retainHistory(now+historyWindow.Milliseconds()+1) ||
		!reflect.DeepEqual(row.Entries, []Entry{password, vault}) || row.HistoryExpiresAt != nil {
		t.Fatal("vault-only document was scheduled for expiry", row)
	}
}
