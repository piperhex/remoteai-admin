package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/piperhex/remoteai-admin/internal/clientupdates"
	"github.com/piperhex/remoteai-admin/internal/platform"
	"golang.org/x/crypto/bcrypt"
)

func (f *updateFixture) accountAction(srv *httptest.Server, path string, body platform.JSON) platform.JSON {
	f.t.Helper()
	data, _ := json.Marshal(body)
	res, err := http.Post(srv.URL+"/auth/"+path, "application/json", bytes.NewReader(data))
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var result platform.JSON
	if res.StatusCode != http.StatusCreated || json.NewDecoder(res.Body).Decode(&result) != nil {
		f.t.Fatalf("auth/%s: %d", path, res.StatusCode)
	}
	return result
}

func (f *updateFixture) profileStream(srv *httptest.Server, token string) *websocket.Conn {
	f.t.Helper()
	conn := f.connect(srv, clientupdates.Path, platform.JSON{"type": "subscribe", "accessToken": token, "topics": []string{"profile"}})
	f.read(conn, "ready")
	msg := f.read(conn, "snapshot")
	if msg["data"].(platform.JSON)["sid"] != nil {
		f.t.Fatal("session metadata escaped into profile")
	}
	return conn
}

func clientSessionID(t *testing.T, tokens platform.JSON) string {
	t.Helper()
	decode := func(name string) jwt.MapClaims {
		claims := jwt.MapClaims{}
		if _, _, err := jwt.NewParser().ParseUnverified(tokens[name].(string), claims); err != nil {
			t.Fatal(err)
		}
		return claims
	}
	access, refresh := decode("accessToken"), decode("refreshToken")
	sid, _ := access["sid"].(string)
	if uuid.Validate(sid) != nil || sid != refresh["sid"] || sid == refresh["tokenId"] || access["tokenId"] != nil {
		t.Fatal("invalid session identifier or leaked refresh ID")
	}
	return sid
}

func TestClientUpdatesLogoutIsolatesLoginsAndSurvivesRotation(t *testing.T) {
	f := updatesFixture(t)
	writer, _ := f.serve()
	reader, _ := f.serve()
	input := platform.JSON{"email": f.owner + "@example.test", "password": uuid.NewString()}
	pwd, err := bcrypt.GenerateFromPassword([]byte(input["password"].(string)), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET "passwordHash"=? WHERE id=?`, string(pwd), f.owner)
	first := f.accountAction(writer, "login", input)
	second := f.accountAction(writer, "login", input)
	id := clientSessionID(t, first)
	if id == clientSessionID(t, second) {
		t.Fatal("independent sessions share an id")
	}
	initial := f.profileStream(reader, first["accessToken"].(string))
	other := f.profileStream(reader, second["accessToken"].(string))
	legacy := f.profileStream(reader, f.token)
	old := platform.JSON{"refreshToken": first["refreshToken"]}
	rotated := f.accountAction(writer, "refresh", old)
	recovered := f.accountAction(reader, "refresh", old)
	if clientSessionID(t, rotated) != id || clientSessionID(t, recovered) != id || recovered["refreshToken"] != rotated["refreshToken"] {
		t.Fatal("rotation or refresh recovery changed session")
	}
	conn := f.profileStream(writer, recovered["accessToken"].(string))
	ping := func(c *websocket.Conn) {
		if err := c.WriteJSON(platform.JSON{"type": "ping"}); err != nil {
			t.Fatal(err)
		}
		f.read(c, "pong")
	}
	ping(initial)
	f.accountAction(writer, "logout", platform.JSON{"refreshToken": recovered["refreshToken"]})
	reconnect := f.connect(reader, clientupdates.Path, platform.JSON{"type": "subscribe", "accessToken": first["accessToken"], "topics": []string{"profile"}})
	for _, target := range []*websocket.Conn{conn, initial, reconnect} {
		_ = target.SetReadDeadline(time.Now().Add(4 * time.Second))
		_, _, err := target.ReadMessage()
		if !websocket.IsCloseError(err, 4001) {
			t.Fatalf("logged-out session survived: %v", err)
		}
	}
	ping(other)
	ping(legacy)
}
