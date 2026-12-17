package mailbox

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/client"
)

func folderTestClient(t *testing.T, capabilities string, reply func(string) (string, bool)) *client.Client {
	t.Helper()
	local, peer := net.Pipe()
	t.Cleanup(func() { local.Close() })
	go func() {
		defer peer.Close()
		fmt.Fprintf(peer, "* PREAUTH [CAPABILITY IMAP4rev1 %s] ready\r\n", capabilities)
		lines := bufio.NewScanner(peer)
		for lines.Scan() {
			tag, cmd, _ := strings.Cut(lines.Text(), " ")
			if cmd == "CAPABILITY" {
				fmt.Fprintf(peer, "* CAPABILITY IMAP4rev1 %s\r\n%s OK done\r\n", capabilities, tag)
				continue
			}
			if data, ok := reply(cmd); ok {
				fmt.Fprintf(peer, "%s%s OK done\r\n", data, tag)
			} else {
				fmt.Fprintf(peer, "%s BAD unsupported command\r\n", tag)
			}
		}
	}()
	conn, err := client.New(local)
	if err != nil {
		t.Fatal(err)
	}
	conn.Timeout = 3 * time.Second
	return conn
}

func TestFolderListStatus(t *testing.T) {
	conn := folderTestClient(t, "LIST-STATUS", func(cmd string) (string, bool) {
		if cmd != `LIST "" "*" RETURN (STATUS (MESSAGES))` {
			return "", false
		}
		return "* LIST () \"/\" INBOX\r\n* LIST () \"/\" Drafts\r\n* LIST () \"/\" Archive\r\n" +
			"* STATUS Drafts (MESSAGES 0)\r\n* STATUS INBOX (MESSAGES 208)\r\n", true
	})
	folders, err := listFolders(conn)
	if err != nil || len(folders) != 3 || folders[0].ID != "INBOX" || folders[0].Total == nil ||
		*folders[0].Total != 208 || folders[1].ID != "Archive" || folders[1].Total != nil ||
		folders[2].Total == nil || *folders[2].Total != 0 {
		t.Fatal(folders, err)
	}
}

func TestQuickDirectoryNeverSerializesIndividualStatusCommands(t *testing.T) {
	const list = `LIST "" "*"`
	const data = "* LIST () \"/\" Archive\r\n* LIST () \"/\" INBOX\r\n"
	for _, tc := range []struct {
		name, capabilities, accepted, response string
		pending                                bool
	}{
		{"plain", "", list, data, true},
		{"bulk", "LIST-STATUS", list + " RETURN (STATUS (MESSAGES))", data + "* STATUS INBOX (MESSAGES 3)\r\n", false},
		{"fallback", "LIST-STATUS SPECIAL-USE", list, data, true},
		{"empty", "", list, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			conn := folderTestClient(t, tc.capabilities, func(cmd string) (string, bool) {
				if strings.HasPrefix(cmd, "STATUS ") {
					count.Add(1)
				}
				return tc.response, cmd == tc.accepted
			})
			folders, pending, err := availableFolders(conn)
			if err != nil || pending != tc.pending || count.Load() != 0 {
				t.Fatal(folders, pending, err, count.Load())
			}
			if tc.response != "" && (len(folders) != 2 || folders[0].ID != "INBOX" ||
				(folders[0].Total == nil) != tc.pending) {
				t.Fatal("unexpected directory or counts", folders)
			}
		})
	}
}

func TestFolderListGmailRolesAndCounts(t *testing.T) {
	conn := folderTestClient(t, "SPECIAL-USE LIST-STATUS", func(cmd string) (string, bool) {
		if cmd != `LIST "" "*" RETURN (SPECIAL-USE STATUS (MESSAGES))` {
			return "", false
		}
		return "* LIST (\\Noselect) \"/\" \"Other container\"\r\n" +
			"* LIST (\\HasChildren \\NonExistent) \"/\" \"[Gmail]\"\r\n" +
			"* LIST (\\Drafts) \"/\" \"[Gmail]/Brouillons\"\r\n" +
			"* LIST (\\HasChildren) \"/\" \"Projects\"\r\n" +
			"* LIST () \"/\" \"Projects/Drafts\"\r\n" +
			"* STATUS \"[Gmail]/Brouillons\" (MESSAGES 8)\r\n", true
	})
	folders, err := listFolders(conn)
	if err != nil || len(folders) != 3 {
		t.Fatal(folders, err)
	}
	if folders[0].ID != "Projects" || folders[1].ID != "Projects/Drafts" || folders[1].Role != "" {
		t.Fatal("selectable user folders changed", folders)
	}
	drafts := folders[2]
	if drafts.ID != "[Gmail]/Brouillons" || drafts.Role != "drafts" || drafts.Total == nil || *drafts.Total != 8 {
		t.Fatal("missing original ID, special use or count", drafts)
	}
}

func TestFolderListExtensionFallbacks(t *testing.T) {
	const plain = `LIST "" "*"`
	const withRole = plain + " RETURN (SPECIAL-USE)"
	for _, tc := range []struct{ name, capabilities, accepted string }{
		{"single-status", "SPECIAL-USE", withRole},
		{"bulk-rejected", "SPECIAL-USE LIST-STATUS", withRole},
		{"special-use-rejected", "SPECIAL-USE LIST-STATUS", plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := folderTestClient(t, tc.capabilities, func(cmd string) (string, bool) {
				switch cmd {
				case tc.accepted:
					return "* LIST (\\Sent) \"/\" Sent\r\n", true
				case "STATUS Sent (MESSAGES)", `STATUS "Sent" (MESSAGES)`:
					return "* STATUS Sent (MESSAGES 4)\r\n", true
				}
				return "", false
			})
			folders, err := listFolders(conn)
			if err != nil || len(folders) != 1 || folders[0].Role != "sent" ||
				folders[0].Total == nil || *folders[0].Total != 4 {
				t.Fatal(folders, err)
			}
		})
	}
}
