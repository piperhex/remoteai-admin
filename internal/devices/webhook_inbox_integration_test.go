//go:build integration

package devices

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestWebhookInboxIndexAndHeaders(t *testing.T) {
	f := setupWebhookFixture(t)
	const path = AccountHooksPath + "?inbox=index"
	f.call(path, "unauthorized", "", 401)
	if index := f.call(path, "account", "", 200)["index"].([]any); len(index) != 0 {
		t.Fatal(index)
	}
	hook := f.account(`{"action":"create","name":"Reviews","deviceId":"`+f.device+`"}`, 201)
	message := strings.Repeat("界", 120) + "private-tail"
	result := f.call("/api/v1/webhooks/"+hook["id"].(string), hook["key"].(string),
		`{"action":"message","title":"Hello %_","message":"`+message+`","requestId":"one"}`, 200)
	id := result["messageId"].(string)
	dashboard := f.call(path, "account", "", 200)
	index := dashboard["index"].([]any)
	if len(index) != 1 || dashboard["messages"] != nil || dashboard["computers"] == nil || dashboard["hooks"] == nil {
		t.Fatal(dashboard)
	}
	status := index[0].(map[string]any)
	if len(status) != 2 || status["id"] != id || status["handled"] != false {
		t.Fatal(status)
	}
	for _, legacy := range []string{AccountHooksPath, "/api/v1/devices/" + f.device + "/webhooks?inbox=index"} {
		reply := f.call(legacy, "account", "", 200)
		if reply["index"] != nil || len(reply["messages"].([]any)) != 1 {
			t.Fatal("legacy dashboard changed", reply)
		}
	}
	header := `{"action":"inboxHeaders","ids":["` + id + `"]}`
	f.call(AccountHooksPath, "unauthorized", header, 401)
	f.settings(f.device, header, 400)
	row := f.account(header, 200)["headers"].([]any)[0].(map[string]any)
	if row["id"] != id || row["message"] != nil || row["handled"] != nil || row["title"] != "Hello %_" || row["source"] != "Reviews" {
		t.Fatal(row)
	}
	f.account(`{"action":"resolve","id":"`+id+`"}`, 200)
	for query, count := range map[string]int{"reviews": 1, "HELLO %_": 1, "_%": 0, "private-tail": 1, "界": 1} {
		page := f.account(`{"action":"inboxIndex","search":"`+query+`"}`, 200)
		found := page["index"].([]any)
		if len(found) != count || count > 0 && found[0].(map[string]any)["handled"] != true {
			t.Fatal(query, page)
		}
	}
	if f.account(`{"action":"open","id":"`+id+`"}`, 200)["message"] != message {
		t.Fatal("full message lost")
	}
	if err := f.db.Exec("UPDATE webhook_messages SET forward_device_id=?,thread_id='forwarded' WHERE id=?",
		f.second, id).Error; err != nil {
		t.Fatal(err)
	}
	latest := f.call(path, "account", "", 200)["index"].([]any)[0].(map[string]any)
	if len(latest) != 4 || latest["forwardDeviceId"] != f.second || latest["threadId"] != "forwarded" {
		t.Fatal(latest)
	}
	headerAfter := f.account(header, 200)["headers"].([]any)[0].(map[string]any)
	if len(headerAfter) != 6 || headerAfter["deviceId"] != f.device || headerAfter["createdAt"] != row["createdAt"] {
		t.Fatal("forwarding changed the immutable delivery header", headerAfter)
	}
	f.account(`{"action":"inboxHeaders","ids":["`+id+`","`+uuid.NewString()+`"]}`, 409)
	f.principal = uuid.NewString()
	if len(f.call(path, "account", "", 200)["index"].([]any)) != 0 {
		t.Fatal("another account could read the index")
	}
	f.account(header, 409)
	f.principal = f.owner
	f.account(`{"action":"remove","id":"`+id+`"}`, 200)
	f.account(header, 409)
}

func TestWebhookInboxStableIndexCursor(t *testing.T) {
	f := setupWebhookFixture(t)
	if err := f.db.Exec(`INSERT INTO webhook_messages
		(id,owner_id,device_id,hook_id,source,request_id,title,message,created_at)
		SELECT gen_random_uuid(),?,CASE WHEN n <= ? THEN ?::uuid ELSE ?::uuid END,gen_random_uuid(),
		'fixture',n::text,'subject','message',now() FROM generate_series(1, ?) n`,
		f.owner, maxInbox, f.device, f.second, maxInbox+3).Error; err != nil {
		t.Fatal(err)
	}
	first := f.call(AccountHooksPath+"?inbox=index", "account", "", 200)
	list := first["index"].([]any)
	if len(list) != maxInbox {
		t.Fatal("wrong page size", len(list))
	}
	last := list[len(list)-1].(map[string]any)["id"].(string)
	f.account(`{"action":"remove","id":"`+last+`"}`, 200)
	next := f.account(fmt.Sprintf(`{"action":"inboxIndex","cursor":%q}`, first["nextCursor"]), 200)
	rest := next["index"].([]any)
	if len(rest) != 3 || next["nextCursor"] != nil || rest[0].(map[string]any)["id"].(string) >= last {
		t.Fatal("wrong page after deleting cursor", next)
	}
}

func TestWebhookInboxRejectsAmbiguousReads(t *testing.T) {
	f := setupWebhookFixture(t)
	id := uuid.NewString()
	ids := make([]string, maxInboxHeaders+1)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	tooMany, _ := json.Marshal(ids)
	for _, body := range []string{
		`{"action":"inboxIndex","cursor":"bad"}`, `{"action":"inboxHeaders","ids":[]}`,
		`{"action":"inboxHeaders","ids":["bad"]}`, `{"action":"inboxHeaders","ids":null}`,
		`{"action":"inboxHeaders","ids":["` + id + `","` + strings.ToUpper(id) + `"]}`,
		`{"action":"inboxHeaders","ids":` + string(tooMany) + `}`,
		`{"action":"inboxHeaders","ids":["` + id + `"],"IDS":["` + id + `"]}`,
		`{"action":"pending","ids":["` + id + `"]}`,
		`{"action":"inboxIndex","deviceId":"` + f.device + `"}`,
		`{"action":"inboxIndex","search":"` + strings.Repeat("界", 342) + `"}`,
		`{"action":"inboxIndex","search":"a\u0000b"}`,
		`{"action":"inboxIndex","ids":["` + id + `"]}`,
		`{"action":"inboxHeaders","ids":["` + id + `"],"search":"review"}`,
	} {
		f.account(body, 400)
	}
}

func TestWebhookSelectedStatuses(t *testing.T) {
	f := setupWebhookFixture(t)
	first, second, missing := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for i, id := range []string{first, second} {
		if err := f.db.Exec(`INSERT INTO webhook_messages
        (id,owner_id,device_id,hook_id,source,request_id,title,message,created_at,thread_id,handled)
        VALUES (?,?,?,gen_random_uuid(),'fixture',?,'secret title','secret body',now(),'private',?)`,
			id, f.owner, f.device, id, i == 1).Error; err != nil {
			t.Fatal(err)
		}
	}
	if f.call(AccountHooksPath+"?inbox=index", "account", "", 200)["inboxStatuses"] != true {
		t.Fatal("missing status query capability")
	}
	ids := []string{second, missing, first}
	body := func(ids []string) string {
		raw, _ := json.Marshal(ids)
		return `{"action":"inboxStatuses","ids":` + string(raw) + `}`
	}
	f.call(AccountHooksPath, "unauthorized", body(ids), 401)
	f.settings(f.device, body(ids), 400)
	check := func(want ...any) {
		t.Helper()
		reply := f.account(body(ids), 200)
		rows := reply["statuses"].([]any)
		if len(reply) != 1 || len(rows) != len(ids) {
			t.Fatal(reply)
		}
		for i, value := range rows {
			row := value.(map[string]any)
			handled, ok := row["handled"]
			if !ok || len(row) != 2 || row["id"] != ids[i] || handled != want[i] {
				t.Fatal(reply)
			}
		}
	}
	check(true, nil, false)
	f.principal = uuid.NewString()
	check(nil, nil, nil)
	f.principal = f.owner
	f.account(`{"action":"resolve","id":"`+first+`"}`, 200)
	f.account(`{"action":"remove","id":"`+second+`"}`, 200)
	check(nil, nil, true)
	f.account(body([]string{first, first}), 400)
	f.account(body([]string{}), 400)
	f.account(body([]string{"bad"}), 400)
	f.account(`{"action":"inboxStatuses","ids":["`+first+`"],"cursor":"invalid"}`, 400)
	many := make([]string, maxInboxStatuses+1)
	for i := range many {
		many[i] = uuid.NewString()
	}
	f.account(body(many), 400)
	if n := len(f.account(body(many[:maxInboxStatuses]), 200)["statuses"].([]any)); n != maxInboxStatuses {
		t.Fatal(n)
	}
}
