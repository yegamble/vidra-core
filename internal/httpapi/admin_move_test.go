package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/video"
)

func TestDirectStaffMove(t *testing.T) {
	var moves []uuid.UUID
	srv, repo, own := ownershipServer(t, video.WithMoveHook(func(_ context.Context, _, from uuid.UUID, _ bool) {
		moves = append(moves, from)
	}))
	admin := createChannelFor(t, srv, "root", "root@example.test", "root")
	mod := createChannelFor(t, srv, "mia", "mia@example.test", "mia")
	setRole(t, repo.users, "mia@example.test", "moderator")
	owner := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	bob := createChannelFor(t, srv, "bob", "bob@example.test", "books")
	if rec := postJSONAuth(srv, "/api/v1/channels", `{"handle":"art","display_name":"Art"}`, bob); rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	from, target := channelIDOf(t, srv, "ada"), channelIDOf(t, srv, "art")
	id := createPublishedVideo(t, srv, owner, "ada", `{"title":"Hidden clip","privacy":"private"}`)
	path := "/api/v1/admin/videos/" + id
	lookup := path + "/move-targets?username=BOB"
	if got := getWithAuth(srv, lookup, owner); got.Code != 403 {
		t.Fatalf("nonstaff recipient lookup = %d", got.Code)
	}
	got := getWithAuth(srv, lookup, mod)
	var targets videoMoveTargets
	if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &targets) != nil || targets.ChannelID.String() != from || len(targets.Channels) != 2 {
		t.Fatalf("recipient picker = %d %s", got.Code, got.Body.String())
	}
	payload := func(source, dest, name string) string {
		return `{"from_channel_id":"` + source + `","channel_id":"` + dest + `","username":"` + name + `"}`
	}
	body := payload(from, target, "bob")
	move := func(token, data string, status int) {
		t.Helper()
		if rec := postJSONAuth(srv, path+"/move", data, token); rec.Code != status {
			t.Fatalf("move = %d %s, want %d", rec.Code, rec.Body.String(), status)
		}
	}
	move("", body, 401)
	move(owner, body, 403)
	move(bob, body, 403)
	move(mod, "{}", 422)
	move(admin, payload(from, target, "nobody"), 404)
	move(admin, payload(from, target, "mia"), 404)
	move(admin, payload(uuid.NewString(), target, "bob"), 409)
	recipient := repo.users.users["bob@example.test"]
	for _, ch := range targets.Channels {
		if ch.OwnerID != recipient.ID {
			t.Fatal("picker returned a channel of a different user")
		}
	}
	recipient.IsActive = false
	repo.users.users["bob@example.test"] = recipient
	move(admin, body, 404)
	recipient.IsActive = true
	quota := int64(3)
	recipient.StorageQuotaBytes = &quota
	repo.users.users["bob@example.test"] = recipient
	move(mod, body, 422)
	recipient.StorageQuotaBytes = nil
	repo.users.users["bob@example.test"] = recipient
	own.inFlight = func(uuid.UUID) bool { return true }
	move(admin, body, 409)
	own.inFlight = func(uuid.UUID) bool { return false }
	draft := createVideo(t, srv, owner, "ada", `{"title":"Not ready","privacy":"private"}`)
	if got := postJSONAuth(srv, "/api/v1/admin/videos/"+draft+"/move", body, mod); got.Code != 409 {
		t.Fatalf("draft transfer = %d", got.Code)
	}
	if len(moves) != 0 || repo.videos[uuid.MustParse(id)].ChannelID.String() != from {
		t.Fatal("a refused move changed state")
	}
	var buf bytes.Buffer
	srv.logger = slog.New(slog.NewJSONHandler(&buf, nil))
	move(mod, body, 204)
	row := repo.videos[uuid.MustParse(id)]
	if row.ChannelID.String() != target || row.OwnerID != recipient.ID || row.Privacy != "private" || len(own.rows) != 0 {
		t.Fatal("expected immediate transfer without an offer or visibility change")
	}
	event := findAudit(auditEvents(t, &buf), "content.video.move", "success")
	if event["actor_id"] != repo.users.users["mia@example.test"].ID.String() || event["resource_id"] != id || bytes.Contains(buf.Bytes(), []byte("Hidden clip")) {
		t.Errorf("direct move audit = %v", event)
	}
	move(admin, body, 409)
	move(admin, payload(target, from, "ada"), 204)
	if len(moves) != 2 || moves[0].String() != from || moves[1].String() != target {
		t.Fatalf("move hooks = %v", moves)
	}
}
