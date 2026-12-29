package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/clientupdates"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func (f *updateFixture) grantAdminPermissions(permissions ...string) {
	f.t.Helper()
	for _, permission := range permissions {
		f.exec(`INSERT INTO rbac_permissions(code,"group",name) VALUES (?, 'test', ?) ON CONFLICT DO NOTHING`, permission, permission)
		f.exec(`INSERT INTO rbac_role_permissions("roleCode","permissionCode") SELECT role,? FROM users WHERE id=?`, permission, f.owner)
	}
	f.exec(`UPDATE rbac_roles SET name=name WHERE code=(SELECT role FROM users WHERE id=?)`, f.owner)
}

func TestAdminUpdatesHTTPParityAndCrossInstanceWrites(t *testing.T) {
	f := updatesFixture(t)
	f.grantAdminPermissions("admin.dashboard.read", "admin.chat-settings.read", "admin.users.read", "admin.chat-traffic.read", "admin.chat-traffic.manage")
	reader, _ := f.serve()
	writer, publisher := f.serve()
	month := "2026-07"
	paths := map[string]string{
		"admin-traffic":         "/admin/api/chat-traffic/users?month=" + month + "&search=" + f.owner + "&page=1&pageSize=10&sortBy=monthUsedBytes&sortOrder=asc",
		"admin-traffic-user":    "/admin/api/chat-traffic/users/" + f.owner + "?month=" + month,
		"admin-lounge-presence": "/admin/api/lounge/presence",
		"admin-turn-quota":      "/admin/api/chat-settings/turn-relay",
		"admin-bandwidth":       "/admin/api/dashboard/bandwidth",
	}
	topics := []string{}
	for name := range paths {
		topics = append(topics, name)
	}
	sid := uuid.NewString()
	token := f.sign(jwt.MapClaims{"sub": f.owner, "iss": "codex-switch", "sid": sid, "exp": time.Now().Add(time.Minute).Unix()})
	msg := platform.JSON{"type": "subscribe", "accessToken": token, "topics": topics,
		"traffic":     platform.TrafficQuery{Month: month, Search: f.owner, Page: 1, PageSize: 10, SortBy: "monthUsedBytes", SortOrder: "asc"},
		"trafficUser": platform.TrafficQuery{Month: month, UserID: f.owner}}
	conn := f.connect(reader, clientupdates.AdminPath, msg)
	if len(f.read(conn, "ready")["topics"].([]any)) != len(paths) {
		t.Fatal("admin topic rejected")
	}
	check := func(count int) {
		t.Helper()
		seen := map[string]bool{}
		for len(seen) < count {
			frame := f.read(conn, "snapshot")
			name := frame["topic"].(string)
			if count == 2 && !strings.HasPrefix(name, "admin-traffic") {
				continue
			}
			want := f.http(reader, "GET", paths[name], "").(platform.JSON)
			got := frame["data"].(platform.JSON)
			switch name {
			case "admin-turn-quota":
				delete(want, "checkedAt")
				delete(got, "checkedAt")
			case "admin-bandwidth":
				for _, data := range []platform.JSON{want, got} {
					if len(data["history"].([]any)) != 60 || data["sampledAt"] == nil {
						t.Fatal("no bandwidth samples")
					}
					delete(data, "sampledAt")
					for _, sample := range data["history"].([]any) {
						delete(sample.(platform.JSON), "time")
					}
				}
			}
			if !reflect.DeepEqual(want, got) {
				t.Errorf("%s differs from GET", name)
			}
			seen[name] = true
		}
	}
	check(len(paths))
	f.http(writer, "PATCH", "/admin/api/chat-traffic/users/"+f.owner+"/limit", `{"monthlyLimitBytes":4567}`)
	check(2)
	publisher.Updates.RevokeSession(f.owner, sid, time.Minute)
	reconnect := f.connect(reader, clientupdates.AdminPath, msg)
	for _, c := range []*websocket.Conn{conn, reconnect} {
		_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
		_, _, err := c.ReadMessage()
		if !websocket.IsCloseError(err, 4001) {
			t.Fatalf("revoked management session still active: %v", err)
		}
	}
}

func TestAdminUpdatesOfficialOAuthProjectionAndOwnership(t *testing.T) {
	f := updatesFixture(t)
	srv, deps := f.serve()
	id := strings.ReplaceAll(uuid.NewString(), "-", "") + "0123456789"
	key := "admin:official-account-oauth:" + id
	defer deps.Redis.Del(t.Context(), key)
	save := func(owner string) {
		data, _ := json.Marshal(platform.JSON{"ownerId": owner, "status": "complete", "account": platform.JSON{
			"id": f.account, "email": "test@example.test", "auth": "private", "note": "private"}})
		if err := deps.Redis.Set(t.Context(), key, data, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	msg := platform.JSON{"type": "subscribe", "sessionId": id, "accessToken": f.token, "topics": []string{"admin-official-oauth"}}
	restricted := f.connect(srv, clientupdates.AdminPath, msg)
	_ = restricted.SetReadDeadline(time.Now().Add(4 * time.Second))
	if _, _, err := restricted.ReadMessage(); !websocket.IsCloseError(err, 4003) {
		t.Fatal("granted self account writer access to official session", err)
	}
	f.grantAdminPermissions("admin.official-accounts.manage-own")
	save(uuid.NewString())
	other := f.connect(srv, clientupdates.AdminPath, msg)
	f.read(other, "ready")
	if f.read(other, "error")["code"] != "forbidden" {
		t.Fatal("cross-owner official session")
	}
	other.Close()
	save(f.owner)
	own := f.connect(srv, clientupdates.AdminPath, msg)
	f.read(own, "ready")
	want := platform.JSON{"status": "complete", "account": platform.JSON{"id": f.account, "email": "test@example.test"}}
	if !reflect.DeepEqual(f.read(own, "snapshot")["data"], want) {
		t.Fatal("incorrect official account projection")
	}
	msg["topics"] = []string{"oauth"}
	personal := f.connect(srv, clientupdates.Path, msg)
	f.read(personal, "ready")
	if f.read(personal, "error")["code"] != "expired" {
		t.Fatal("personal OAuth accessed the official session")
	}
}
