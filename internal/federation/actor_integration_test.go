//go:build integration

// Integration test: proves actor-key minting persists against a REAL PostgreSQL
// (migrations applied). Run via `make test-integration` (backend-integration CI).
package federation_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/federation"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/store/storetest"
)

func publishFixtureProfile(t *testing.T, ctx context.Context, q *sqlcgen.Queries, id uuid.UUID) {
	t.Helper()
	public := true
	if _, err := q.UpdateUserProfile(ctx, sqlcgen.UpdateUserProfileParams{ID: id, ProfilePublic: &public}); err != nil {
		t.Fatal(err)
	}
}

func TestActorKeyMintingPersists(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
		Username:     "fed_" + suf,
		Email:        "fed_" + suf + "@example.test",
		PasswordHash: "x",
		Role:         "user",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	publishFixtureProfile(t, ctx, q, u.ID)
	svc := federation.NewService(q, federation.WithBaseURL("https://videos.example"))

	// Mint on first fetch; the key is served and persisted.
	a1, err := svc.AccountActor(ctx, u.Username)
	if err != nil {
		t.Fatalf("AccountActor (mint): %v", err)
	}
	if !strings.Contains(a1.PublicKey.PublicKeyPem, "BEGIN PUBLIC KEY") {
		t.Fatalf("no public key minted")
	}
	row, err := q.GetAccountActorKey(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetAccountActorKey after mint: %v", err)
	}
	if row.PublicKeyPem != a1.PublicKey.PublicKeyPem {
		t.Errorf("stored public key differs from served")
	}
	if !strings.Contains(row.PrivateKeyPem, "BEGIN PRIVATE KEY") {
		t.Errorf("private key not persisted (dev raw expected): %q", row.PrivateKeyPem)
	}

	// Idempotent: a second fetch reuses the stored key.
	a2, err := svc.AccountActor(ctx, u.Username)
	if err != nil {
		t.Fatalf("AccountActor (reuse): %v", err)
	}
	if a1.PublicKey.PublicKeyPem != a2.PublicKey.PublicKeyPem {
		t.Error("key was re-minted on the second fetch")
	}

	// Channel actors mint too.
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{
		OwnerID: u.ID, Handle: "fedch_" + suf, DisplayName: "Fed Ch",
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	ca, err := svc.ChannelActor(ctx, ch.Handle)
	if err != nil {
		t.Fatalf("ChannelActor (mint): %v", err)
	}
	if ca.Type != "Group" {
		t.Errorf("channel actor type = %q, want Group", ca.Type)
	}
	if _, err := q.GetChannelActorKey(ctx, ch.ID); err != nil {
		t.Errorf("GetChannelActorKey after mint: %v", err)
	}
}

func TestRemoteActorUpsertGet(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	url := "https://remote.example/accounts/bob-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	shared := "https://remote.example/inbox"
	if err := q.UpsertRemoteActor(ctx, sqlcgen.UpsertRemoteActorParams{
		ActorUrl: url, ActorType: "Person", PreferredUsername: "bob",
		Domain: "remote.example", InboxUrl: url + "/inbox", SharedInboxUrl: &shared,
		PublicKeyPem: "PEM-v1", FollowersUrl: url + "/followers",
	}); err != nil {
		t.Fatalf("UpsertRemoteActor insert: %v", err)
	}
	got, err := q.GetRemoteActor(ctx, url)
	if err != nil {
		t.Fatalf("GetRemoteActor: %v", err)
	}
	if got.PublicKeyPem != "PEM-v1" || got.SharedInboxUrl == nil || *got.SharedInboxUrl != shared {
		t.Errorf("row = %+v", got)
	}
	// Upsert again (ON CONFLICT DO UPDATE) refreshes the key.
	if err := q.UpsertRemoteActor(ctx, sqlcgen.UpsertRemoteActorParams{
		ActorUrl: url, ActorType: "Person", PreferredUsername: "bob",
		Domain: "remote.example", InboxUrl: url + "/inbox", SharedInboxUrl: nil,
		PublicKeyPem: "PEM-v2", FollowersUrl: url + "/followers",
	}); err != nil {
		t.Fatalf("UpsertRemoteActor update: %v", err)
	}
	got2, err := q.GetRemoteActor(ctx, url)
	if err != nil {
		t.Fatalf("GetRemoteActor after update: %v", err)
	}
	if got2.PublicKeyPem != "PEM-v2" || got2.SharedInboxUrl != nil {
		t.Errorf("after upsert row = %+v, want key PEM-v2 and null shared inbox", got2)
	}
}

func TestInboxFollowPersists(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
		Username: "fed_" + suf, Email: "fed_" + suf + "@example.test", PasswordHash: "x", Role: "user",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{
		OwnerID: u.ID, Handle: "fedch" + suf, DisplayName: "Fed Ch",
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	svc := federation.NewService(q, federation.WithBaseURL("https://videos.example"))
	remote := "https://remote.example/accounts/carol" + suf
	body := []byte(`{"id":"https://remote.example/act/` + suf +
		`","type":"Follow","actor":"` + remote +
		`","object":"https://videos.example/video-channels/fedch` + suf + `"}`)

	if err := svc.HandleInbox(ctx, remote, body); err != nil {
		t.Fatalf("HandleInbox: %v", err)
	}
	n, err := q.CountRemoteFollowers(ctx, ch.ID)
	if err != nil {
		t.Fatalf("CountRemoteFollowers: %v", err)
	}
	if n != 1 {
		t.Fatalf("remote followers = %d, want 1", n)
	}
	// Idempotent: replaying the same activity does not double-count.
	if err := svc.HandleInbox(ctx, remote, body); err != nil {
		t.Fatalf("HandleInbox replay: %v", err)
	}
	if n2, _ := q.CountRemoteFollowers(ctx, ch.ID); n2 != 1 {
		t.Errorf("after replay remote followers = %d, want 1 (deduped)", n2)
	}
}

func TestDeliveryQueuePersistsClaimReschedule(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Claims from the delivery queue, so it gets one to itself (see integrationStore).
	st, err := store.New(ctx, storetest.PrivateDeliveryQueue(t, dsn))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
		Username: "fed_" + suf, Email: "fed_" + suf + "@example.test", PasswordHash: "x", Role: "user",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{OwnerID: u.ID, Handle: "fedch" + suf, DisplayName: "Ch"})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	inbox := "https://remote.example/inbox/" + suf
	if err := q.EnqueueDelivery(ctx, sqlcgen.EnqueueDeliveryParams{
		InboxUrl:             inbox,
		Payload:              []byte(`{"type":"Accept"}`),
		SigningChannelID:     pgtype.UUID{Bytes: ch.ID, Valid: true},
		SigningChannelHandle: ch.Handle,
	}); err != nil {
		t.Fatalf("EnqueueDelivery: %v", err)
	}

	find := func() *sqlcgen.ClaimDueDeliveriesRow {
		rows, err := q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 100, LeaseSeconds: 300})
		if err != nil {
			t.Fatalf("ClaimDueDeliveries: %v", err)
		}
		for i := range rows {
			if rows[i].InboxUrl == inbox {
				return &rows[i]
			}
		}
		return nil
	}

	row := find()
	if row == nil {
		t.Fatal("enqueued delivery not returned as due")
	}
	// Reschedule into the future → no longer due.
	if err := q.RescheduleDelivery(ctx, sqlcgen.RescheduleDeliveryParams{
		ID: row.ID, NextAttemptAt: time.Now().Add(time.Hour), LastError: "boom",
	}); err != nil {
		t.Fatalf("RescheduleDelivery: %v", err)
	}
	if find() != nil {
		t.Error("rescheduled (future) delivery should not be due")
	}
}

func TestAnnounceVideoEnqueuesToFollowers(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Claims from the delivery queue, so it gets one to itself (see integrationStore).
	st, err := store.New(ctx, storetest.PrivateDeliveryQueue(t, dsn))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
		Username: "fed_" + suf, Email: "fed_" + suf + "@example.test", PasswordHash: "x", Role: "user",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{OwnerID: u.ID, Handle: "fedch" + suf, DisplayName: "Ch"})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	// A remote follower with an inbox, accepted.
	remote := "https://remote.example/accounts/dave" + suf
	inbox := remote + "/inbox"
	if err := q.UpsertRemoteActor(ctx, sqlcgen.UpsertRemoteActorParams{
		ActorUrl: remote, ActorType: "Person", PreferredUsername: "dave", Domain: "remote.example",
		InboxUrl: inbox, PublicKeyPem: "pem", FollowersUrl: remote + "/followers",
	}); err != nil {
		t.Fatalf("UpsertRemoteActor: %v", err)
	}
	if err := q.InsertRemoteFollow(ctx, sqlcgen.InsertRemoteFollowParams{
		ChannelID: ch.ID, RemoteActorUrl: remote, FollowActivityUrl: "https://remote.example/f/" + suf,
	}); err != nil {
		t.Fatalf("InsertRemoteFollow: %v", err)
	}

	// A published, public video on that channel.
	v, err := q.CreateVideo(ctx, sqlcgen.CreateVideoParams{
		ChannelID: ch.ID, Title: "Clip", Description: "", Privacy: "public", CommentsPolicy: "enabled",
	})
	if err != nil {
		t.Fatalf("CreateVideo: %v", err)
	}
	if _, err := q.SetVideoState(ctx, sqlcgen.SetVideoStateParams{ID: v.ID, State: "published"}); err != nil {
		t.Fatalf("SetVideoState: %v", err)
	}

	svc := federation.NewService(q, federation.WithBaseURL("https://videos.example"))
	if err := svc.AnnounceVideo(ctx, v.ID); err != nil {
		t.Fatalf("AnnounceVideo: %v", err)
	}

	rows, err := q.ClaimDueDeliveries(ctx, sqlcgen.ClaimDueDeliveriesParams{BatchSize: 500, LeaseSeconds: 300})
	if err != nil {
		t.Fatalf("ClaimDueDeliveries: %v", err)
	}
	found := false
	for _, r := range rows {
		if r.InboxUrl == inbox {
			found = true
		}
	}
	if !found {
		t.Errorf("no Create delivery enqueued to the follower inbox %q", inbox)
	}
}

func TestInboxUndoFollowRemoves(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer st.Close()
	q := st.Queries()

	suf := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	u, err := q.CreateUser(ctx, sqlcgen.CreateUserParams{
		Username: "fed_" + suf, Email: "fed_" + suf + "@example.test", PasswordHash: "x", Role: "user",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	ch, err := q.CreateChannel(ctx, sqlcgen.CreateChannelParams{OwnerID: u.ID, Handle: "fedch" + suf, DisplayName: "Ch"})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	svc := federation.NewService(q, federation.WithBaseURL("https://videos.example"))
	remote := "https://remote.example/accounts/erin" + suf
	object := "https://videos.example/video-channels/fedch" + suf
	follow := []byte(`{"id":"https://remote.example/f/` + suf + `","type":"Follow","actor":"` + remote + `","object":"` + object + `"}`)
	if err := svc.HandleInbox(ctx, remote, follow); err != nil {
		t.Fatalf("HandleInbox Follow: %v", err)
	}
	if n, _ := q.CountRemoteFollowers(ctx, ch.ID); n != 1 {
		t.Fatalf("after follow, followers = %d, want 1", n)
	}

	undo := []byte(`{"id":"https://remote.example/u/` + suf + `","type":"Undo","actor":"` + remote +
		`","object":{"id":"https://remote.example/f/` + suf + `","type":"Follow","actor":"` + remote + `","object":"` + object + `"}}`)
	if err := svc.HandleInbox(ctx, remote, undo); err != nil {
		t.Fatalf("HandleInbox Undo: %v", err)
	}
	if n, _ := q.CountRemoteFollowers(ctx, ch.ID); n != 0 {
		t.Errorf("after undo, followers = %d, want 0", n)
	}
}
