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
			if command != "STATUS INBOX (UNSEEN)" {
				fmt.Fprintf(peer, "%s BAD unexpected command\r\n", tag)
				continue
			}
			fmt.Fprintf(peer, "* STATUS INBOX (UNSEEN 107)\r\n%s OK done\r\n", tag)
		}
	}()
	conn, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	conn.Timeout = 3 * time.Second
	count, err := inboxUnread(conn)
	if err != nil || count == nil || *count != 107 {
		t.Fatal("full inbox status", count, err)
	}
}
