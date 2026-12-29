package clientupdates

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/platform"
)

func TestAdminStreamRequiresJWTAndIsolatesTopicSets(t *testing.T) {
	f := testHub(t, func(u *platform.ClientUpdates) {
		u.Principal = func(_ context.Context, owner string) (*platform.Principal, error) {
			return &platform.Principal{ID: owner, Permissions: []string{"admin.users.read"}}, nil
		}
		u.AdminPresence = func() platform.JSON { return platform.JSON{"onlineCount": 3} }
	})
	for _, token := range []string{"", "bad"} {
		c := f.connectPath(t, AdminPath, request{Type: "subscribe", AccessToken: token, Topics: []string{"admin-lounge-presence"}}, "https://example.test")
		expectClose(t, c, 4001)
	}
	_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.server.URL, "http")+AdminPath+"?accessToken=blocked", nil)
	if err == nil || response == nil || response.StatusCode != http.StatusBadRequest {
		t.Fatal("admin route accepted a URL token")
	}
	response.Body.Close()
	for _, tc := range []struct {
		name string
		code int
	}{{"announcement", 4002}, {"profile", 4002}, {"admin-official-oauth", 4003}, {"admin-traffic", 4003}} {
		conn := f.connectPath(t, AdminPath, request{Type: "subscribe", AccessToken: "user", Topics: []string{tc.name}}, "")
		expectClose(t, conn, tc.code)
	}
	msg := request{Type: "subscribe", AccessToken: "short", Topics: []string{"admin-lounge-presence", "admin-bandwidth"}}
	conn := f.connectPath(t, AdminPath, msg, "https://example.test")
	if !slices.Equal(read(t, conn, "ready").Topics, []string{"admin-lounge-presence"}) || read(t, conn, "error").Code != "forbidden" {
		t.Fatal("wrong scope accepted")
	}
	if got := read(t, conn, "snapshot"); got.Topic != "admin-lounge-presence" || string(got.Data) != `{"onlineCount":3}` {
		t.Fatal(got)
	}
	expectClose(t, conn, 4001)
	msg.Topics = []string{"admin-lounge-presence", "announcement"}
	other := f.connect(t, msg, "")
	if !slices.Equal(read(t, other, "ready").Topics, []string{"announcement"}) || read(t, other, "error").Code != "unknown_topic" {
		t.Fatal("admin data on client path")
	}
}

func TestAdminSubscriptionValidation(t *testing.T) {
	p := &platform.Principal{ID: "reader", Permissions: []string{"admin.chat-traffic.read", "admin.official-accounts.manage-own"}}
	valid := platform.TrafficQuery{Month: "2026-08", Page: 1, PageSize: 20, SortBy: "monthUsedBytes", SortOrder: "desc"}
	msg := request{Traffic: valid, TrafficUser: platform.TrafficQuery{Month: "2026-07", UserID: uuid.NewString()}, SessionID: strings.Repeat("A", 43)}
	for _, name := range []string{"admin-traffic", "admin-traffic-user", "admin-official-oauth"} {
		if code := validateAdminTopic(p, name, msg, true); code != "" {
			t.Fatal(name, code)
		}
		if code := validateAdminTopic(p, name, request{}, true); code == "" {
			t.Fatal("empty input accepted", name)
		}
	}
	for _, bad := range []func(*platform.TrafficQuery){
		func(q *platform.TrafficQuery) { q.PageSize = 101 }, func(q *platform.TrafficQuery) { q.Page = 0 },
		func(q *platform.TrafficQuery) { q.SortBy = "arbitrary" }, func(q *platform.TrafficQuery) { q.SortOrder = "new" },
		func(q *platform.TrafficQuery) { q.Month = "2026-13" }, func(q *platform.TrafficQuery) { q.Month = "1999-11" },
		func(q *platform.TrafficQuery) { q.Search = strings.Repeat("A", 1025) }, func(q *platform.TrafficQuery) { q.UserID = uuid.NewString() },
	} {
		q := valid
		bad(&q)
		if validateAdminTopic(p, "admin-traffic", request{Traffic: q}, true) != "invalid_settings" {
			t.Fatal(q)
		}
	}
}

func TestAdminFeedsIsolateQueriesAndRecheckAfterReads(t *testing.T) {
	var changed, revoked atomic.Bool
	f := testHub(t, func(u *platform.ClientUpdates) {
		u.Principal = func(_ context.Context, id string) (*platform.Principal, error) {
			p := &platform.Principal{ID: id}
			if !revoked.Load() {
				p.Permissions = []string{"admin.chat-traffic.read"}
			}
			return p, nil
		}
		u.AdminContent = func(_ context.Context, name string, q platform.TrafficQuery) (any, time.Duration, error) {
			if q.Search == "revoke" {
				revoked.Store(true)
			}
			return platform.JSON{"search": q.Search, "changed": changed.Load()}, 0, nil
		}
	})
	subscribe := func(search string) *websocket.Conn {
		msg := request{Type: "subscribe", AccessToken: "user", Topics: []string{"admin-traffic"},
			Traffic: platform.TrafficQuery{Month: "2026-08", Page: 1, PageSize: 20, SortBy: "monthBytes", SortOrder: "desc", Search: search}}
		c := f.connectPath(t, AdminPath, msg, "")
		read(t, c, "ready")
		return c
	}
	conns := map[string]*websocket.Conn{"alpha": subscribe("alpha"), "beta": subscribe("beta")}
	for _, update := range []bool{false, true} {
		if update {
			changed.Store(true)
			f.hub.publish("", "admin-traffic")
		}
		for search, c := range conns {
			data := string(read(t, c, "snapshot").Data)
			if !strings.Contains(data, search) || strings.Contains(data, `"changed":true`) != update {
				t.Fatal(data)
			}
		}
	}
	expectClose(t, subscribe("revoke"), 4001)
}
