package mailbox

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"
)

func TestInboxUnreadUsesProviderTotalWithoutOpeningMessages(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	go func() {
		defer peer.Close()
		fmt.Fprint(peer, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, command, _ := strings.Cut(lines.Text(), " ")
			if command != "STATUS INBOX (UNSEEN UIDVALIDITY UIDNEXT MESSAGES)" {
				fmt.Fprintf(peer, "%s BAD unexpected command\r\n", tag)
				continue
			}
			fmt.Fprintf(peer, "* STATUS INBOX (UNSEEN 107 UIDVALIDITY 3 UIDNEXT 201 MESSAGES 190)\r\n%s OK done\r\n", tag)
		}
	}()
	conn, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	conn.Timeout = 3 * time.Second
	status, err := inboxStatus(conn)
	if err != nil || status.Unseen != 107 || status.UidNext != 201 {
		t.Fatal("full inbox status", status, err)
	}
}
