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

func TestFolderListStatus(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	go func() {
		defer peer.Close()
		fmt.Fprint(peer, "* PREAUTH [CAPABILITY IMAP4rev1 LIST-STATUS] ready\r\n")
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, cmd, _ := strings.Cut(lines.Text(), " ")
			if cmd == "CAPABILITY" {
				fmt.Fprintf(peer, "* CAPABILITY IMAP4rev1 LIST-STATUS\r\n%s OK done\r\n", tag)
				continue
			}
			if !strings.HasPrefix(cmd, "LIST ") || !strings.HasSuffix(cmd, " RETURN (STATUS (MESSAGES))") {
				fmt.Fprintf(peer, "%s BAD unexpected command\r\n", tag)
				continue
			}
			fmt.Fprint(peer, "* LIST () \"/\" INBOX\r\n* LIST () \"/\" Drafts\r\n* LIST () \"/\" Archive\r\n")
			fmt.Fprintf(peer, "* STATUS Drafts (MESSAGES 0)\r\n* STATUS INBOX (MESSAGES 208)\r\n%s OK done\r\n", tag)
		}
	}()
	conn, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	conn.Timeout = 3 * time.Second
	folders, err := listFolders(conn)
	if err != nil || len(folders) != 3 || folders[0].ID != "INBOX" || folders[0].Total == nil ||
		*folders[0].Total != 208 || folders[1].ID != "Archive" || folders[1].Total != nil ||
		folders[2].Total == nil || *folders[2].Total != 0 {
		t.Fatal(folders, err)
	}
}
