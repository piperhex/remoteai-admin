package mailbox

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"
)

func poolFixture(t *testing.T) (*service, *atomic.Int32) {
	t.Helper()
	var dials atomic.Int32
	s := &service{dialMail: func(_ context.Context, _ mailEndpoint) (net.Conn, func(), error) {
		dials.Add(1)
		local, peer := net.Pipe()
		t.Cleanup(func() { local.Close() })
		go func() {
			defer peer.Close()
			fmt.Fprint(peer, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
			lines := bufio.NewScanner(peer)
			for lines.Scan() {
				tag, command, _ := strings.Cut(lines.Text(), " ")
				switch {
				case command == "CAPABILITY":
					fmt.Fprint(peer, "* CAPABILITY IMAP4rev1\r\n")
				case strings.HasPrefix(command, "EXAMINE"):
					fmt.Fprint(peer, "* 8 EXISTS\r\n")
				case strings.HasPrefix(command, "STATUS"):
					fmt.Fprint(peer, "* STATUS INBOX (MESSAGES 8 UNSEEN 1 UIDVALIDITY 1 UIDNEXT 9)\r\n")
				}
				fmt.Fprintf(peer, "%s OK done\r\n", tag)
			}
		}()
		return local, func() { local.Close() }, nil
	}}
	return s, &dials
}

var poolAccount = account{ID: "one", OwnerID: "alice", Email: "a@example.test", Provider: "gmail"}
var poolLogin = mailCredential{method: appPassword, secret: "fixture"}

func waitClosed(t *testing.T, c *client.Client) {
	t.Helper()
	select {
	case <-c.LoggedOut():
	case <-time.After(time.Second):
		t.Fatal("connection not retired")
	}
}

func TestExclusiveIMAPReuse(t *testing.T) {
	s, count := poolFixture(t)
	get := func(purpose imapPurpose) imapLease {
		lease, err := s.checkout(t.Context(), poolAccount, poolLogin, purpose)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	first := get(messageIMAP)
	if _, err := first.conn.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	first.release(true)
	next := get(messageIMAP)
	if next.conn != first.conn {
		t.Fatal("a new connection was opened for a subsequent page")
	}
	second := get(messageIMAP)
	if second.conn == next.conn {
		t.Fatal("the same IMAP connection was leased concurrently")
	}
	second.release(true)
	next.release(true)
	waitClosed(t, next.conn)
	status := get(metadataIMAP)
	if _, err := inboxStatus(status.conn); err != nil {
		t.Fatal(err)
	}
	status.release(true)
	if got := count.Load(); got != 3 {
		t.Fatalf("expected two parallel readers and one isolated STATUS connection, got %d", got)
	}
	reading := get(messageIMAP)
	s.retireMailbox(poolAccount)
	waitClosed(t, status.conn)
	reading.release(true)
	waitClosed(t, reading.conn)
}

func TestIMAPLeaseCancellationAndReconnect(t *testing.T) {
	s, count := poolFixture(t)
	get := func(ctx context.Context) imapLease {
		lease, err := s.checkout(ctx, poolAccount, poolLogin, messageIMAP)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	ctx, cancel := context.WithCancel(t.Context())
	first := get(ctx)
	first.release(true)
	cancel()
	ctx, cancel = context.WithCancel(t.Context())
	second := get(ctx)
	if first.conn != second.conn {
		t.Fatal("finished request's cancellation closed a later lease")
	}
	cancel()
	waitClosed(t, second.conn)
	second.release(true)
	failed := get(t.Context())
	failed.release(false)
	waitClosed(t, failed.conn)
	stale := get(t.Context())
	stale.release(true)
	if err := stale.conn.Terminate(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, stale.conn)
	fresh := get(t.Context())
	if count.Load() != 4 || fresh.conn.Noop() != nil {
		t.Fatal("stale or failed connection reused")
	}
	fresh.release(false)
}

func TestIMAPIdentityIsolation(t *testing.T) {
	s, count := poolFixture(t)
	original, err := s.checkout(t.Context(), poolAccount, poolLogin, messageIMAP)
	if err != nil {
		t.Fatal(err)
	}
	original.release(true)
	for _, change := range []func(*account, *mailCredential){
		func(a *account, _ *mailCredential) { a.OwnerID = "bob" },
		func(a *account, _ *mailCredential) { a.ID = "two" },
		func(a *account, _ *mailCredential) { a.Email = "other@example.test" },
		func(_ *account, login *mailCredential) { login.secret = "new password" },
	} {
		a, login := poolAccount, poolLogin
		change(&a, &login)
		other, err := s.checkout(t.Context(), a, login, messageIMAP)
		if err != nil || other.conn == original.conn {
			t.Fatal("another binding obtained an existing session", err)
		}
		other.release(false)
	}
	if count.Load() != 5 {
		t.Fatal("unexpected connections", count.Load())
	}
	s.retireMailbox(poolAccount)
}

func TestMetadataLeaseNeverReusesASelectedMailbox(t *testing.T) {
	s, _ := poolFixture(t)
	lease, err := s.checkout(t.Context(), poolAccount, poolLogin, metadataIMAP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lease.conn.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	lease.release(true)
	waitClosed(t, lease.conn)
}

func TestIMAPKeyChangesWithConnectionSettings(t *testing.T) {
	a := poolAccount
	a.Provider = "other"
	credential := poolLogin
	credential.servers = &mailServers{IMAPHost: "first.example.test", IMAPPort: 993}
	first := sessionKey(a, credential, messageIMAP)
	credential.servers.IMAPHost = "second.example.test"
	second := sessionKey(a, credential, messageIMAP)
	credential.servers.IMAPPort = 143
	third := sessionKey(a, credential, messageIMAP)
	if first == second || second == third {
		t.Error("connection reuse ignored a change of host or port")
	}
}

func TestConsecutiveMailboxPagesReuseOneConnection(t *testing.T) {
	s, count := poolFixture(t)
	defer s.retireMailbox(poolAccount)
	for i := range 10 {
		lease, err := s.checkout(t.Context(), poolAccount, poolLogin, messageIMAP)
		if err != nil {
			t.Fatal(err)
		}
		_, err = lease.conn.Select([]string{"INBOX", "Sent"}[i%2], true)
		lease.release(err == nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if count.Load() != 1 {
		t.Fatal("ten sequential pages should only authenticate IMAP once", count.Load())
	}
}
