package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/video"
)

// Bounded remote-video fields (.ralph/specs/federation-remote-content.md §1):
// truncate, never reject on length.
const (
	maxRemoteTitleLen       = 500
	maxRemoteDescriptionLen = 5000
	// maxObjectBytes bounds a fetched Announce'd object document (§2).
	maxObjectBytes = 1 << 20 // 1 MiB
	// maxThumbnailBytes caps a cached remote thumbnail (§5).
	maxThumbnailBytes = 2 << 20 // 2 MiB
)

// apVideoObject is the subset of an ActivityStreams Video object we ingest.
type apVideoObject struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Content      string          `json:"content"`
	AttributedTo json.RawMessage `json:"attributedTo"`
	Published    string          `json:"published"`
	Duration     string          `json:"duration"`
	URL          json.RawMessage `json:"url"`
	Icon         json.RawMessage `json:"icon"`
	// Sensitive is RAW: PeerTube accepts "true"/"false" strings too
	// (misc.ts:77-79), and a typed bool would fail the whole object's decode.
	Sensitive json.RawMessage `json:"sensitive"`
	// Tag is RAW for the same reason: a malformed `tag` must not fail the
	// object. Only its SensitiveTag entries are read (PeerTube 7.2 nsfwFlags).
	Tag json.RawMessage `json:"tag"`
}

// apSensitiveFlags reads PeerTube's SensitiveTag entries from `tag` and maps
// them to vidra's flags (explicitSex -> sex). Unknown names are dropped, and a
// video that is not sensitive carries no flags (PeerTube does the same).
func apSensitiveFlags(raw json.RawMessage, sensitive bool) []string {
	if !sensitive {
		return nil
	}
	var tags []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &tags) != nil {
		return nil
	}
	var flags []string
	for _, t := range tags {
		if t.Type != "SensitiveTag" {
			continue
		}
		name := t.Name
		if name == "explicitSex" {
			name = "sex"
		}
		flags = append(flags, name)
	}
	return video.NormalizeSensitiveFlags(flags)
}

// apSensitive reads AS `sensitive` the way PeerTube's isBooleanValid does:
// true, "true" or "1"; anything else (absent included) is not sensitive.
func apSensitive(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "true", `"true"`, `"1"`:
		return true
	}
	return false
}

// handleCreateVideo ingests an inbound Create{Video} or Update{Video}
// (remote-content §2, §7). Authority: the activity actor must be the request
// signer, and the object must live on the signer's origin. A video this
// instance does not hold must also be attributed to the signer, and the signer
// must have at least one accepted local follow edge (we only ingest content we
// asked for by following) — otherwise the activity is accepted-and-ignored.
// An Update of a video already held needs neither (heldVideoActor).
func (s *Service) handleCreateVideo(ctx context.Context, act inboxActivity, signerActorURL string) error {
	if act.Actor != signerActorURL {
		return ErrActorMismatch
	}
	var obj apVideoObject
	if err := json.Unmarshal(act.Object, &obj); err != nil || obj.Type != "Video" {
		return nil // not a Video object → accept-and-ignore
	}
	if obj.ID == "" || !sameHost(obj.ID, signerActorURL) {
		return nil
	}
	fallback, err := s.heldVideoActor(ctx, act.Type, obj.ID)
	if err != nil {
		return err
	}
	held := fallback != ""
	if !held {
		if !attributedToIncludes(obj.AttributedTo, signerActorURL) {
			return nil
		}
		ok, err := s.hasAcceptedFollowEdge(ctx, signerActorURL)
		if err != nil {
			return err
		}
		if !ok {
			return nil // nobody here follows this actor → accept-and-ignore
		}
		fallback = signerActorURL
		if act.Type == "Update" {
			if obj, ok = s.originVideo(ctx, obj, signerActorURL); !ok {
				return nil // its origin does not serve it (any more) → accept-and-ignore
			}
		}
	}
	// Its channel when the object names one; else the actor a held video is
	// already stored under, or — for a video new here — the signer.
	owner, err := s.videoOwner(ctx, obj, fallback, signerActorURL)
	if err != nil {
		return nil // unresolvable attribution → accept-and-ignore
	}
	if held {
		return s.updateHeldRemoteVideo(ctx, owner, obj)
	}
	_, err = s.storeRemoteVideo(ctx, owner, obj)
	return err
}

// originVideo re-reads the video an Update names from its origin, for a video
// this instance does not hold: an Update never creates a row from the object
// it carries.
//
// When a video stops being public PeerTube sends a Delete and — if one of its
// own federation jobs was still running — an Update of the same video straight
// after, built from the copy that job loaded while the video was public. Taken
// at its word, that Update put the video back: the interop lab found 4 of 5
// videos made private on PeerTube still listed here. A stock PeerTube kept
// none, because it re-reads an unknown video from its origin (process-update.ts,
// getOrCreateAPVideo) and the origin no longer serves it.
func (s *Service) originVideo(ctx context.Context, inline apVideoObject, signerActorURL string) (apVideoObject, bool) {
	obj, err := s.fetchVideoObject(ctx, inline.ID)
	if err != nil || obj.Type != "Video" || obj.ID != inline.ID || !attributedToIncludes(obj.AttributedTo, signerActorURL) {
		return apVideoObject{}, false
	}
	return obj, true
}

// heldVideoActor returns the actor an Update's video is stored under, or ""
// when the activity is not an Update or this instance does not hold the video.
//
// An edit of a video already held here is its origin editing its own content:
// the authority a Delete has always carried (handleDelete), and the rule
// PeerTube applies to an Update (process-update.ts: the signer and the video
// share a host). It needs no follow edge for the signer. PeerTube sends a
// video's Update as the uploader's ACCOUNT, which nobody follows when the
// follow is of the CHANNEL, so the interop lab saw every such edit answered
// 202 and dropped. The signer of an edit is not its owner: unless the object
// names its channel (videoOwner), the video stays under the actor returned here.
func (s *Service) heldVideoActor(ctx context.Context, activityType, objectURL string) (string, error) {
	if activityType != "Update" {
		return "", nil
	}
	rv, err := s.repo.GetRemoteVideoByObjectURL(ctx, objectURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return rv.RemoteActorUrl, err
}

// handleAnnounce ingests an inbound Announce{Video|url} (remote-content §2): a
// channel announcing a video to its followers. The signer is the announcing
// actor; an unseen object is fetched from its (same-origin) URL through the
// SSRF guard before upsert.
func (s *Service) handleAnnounce(ctx context.Context, act inboxActivity, signerActorURL string) error {
	if act.Actor != signerActorURL {
		return ErrActorMismatch
	}
	objectURL := objectID(act.Object)
	// Only announce objects on the announcer's own origin are ingested — we do
	// not proxy-fetch third-party origins on a remote's say-so.
	if objectURL == "" || !sameHost(objectURL, signerActorURL) {
		return nil
	}
	ok, err := s.hasAcceptedFollowEdge(ctx, signerActorURL)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	// Inline object with full fields? Use it. Otherwise fetch the document.
	var obj apVideoObject
	if err := json.Unmarshal(act.Object, &obj); err != nil || obj.Type == "" {
		fetched, err := s.fetchVideoObject(ctx, objectURL)
		if err != nil {
			return fmt.Errorf("federation: fetch announced object: %w", err)
		}
		obj = fetched
	}
	if obj.Type != "Video" || obj.ID == "" || !sameHost(obj.ID, signerActorURL) {
		return nil
	}
	// Attribution authority: the video's owner actor must share the announcing
	// origin; announces of foreign-attributed objects are ignored.
	fallback := firstAttributedTo(obj.AttributedTo)
	if fallback == "" {
		fallback = signerActorURL
	}
	owner, err := s.videoOwner(ctx, obj, fallback, signerActorURL)
	if err != nil {
		return nil // foreign or unresolvable attribution → accept-and-ignore
	}
	_, err = s.storeRemoteVideo(ctx, owner, obj)
	return err
}

// videoOwner names the actor a remote video is filed under — the CHANNEL it is
// attributed to, else fallback — and makes sure that actor is cached: it is
// the remote_videos FK target, and its own document names the account that
// owns it (remote_actors.attributed_to, the edge an account block travels
// down). The owner must live on the video's origin.
//
// PeerTube attributes a video to [Person, Group] and sends its Create and
// Update as the Person, so "the first attributed actor" and "the signer" are
// both the uploader's ACCOUNT: the interop lab found every PeerTube video
// shown under the account, never its channel.
func (s *Service) videoOwner(ctx context.Context, obj apVideoObject, fallback, signerActorURL string) (string, error) {
	owner := attributedChannel(obj.AttributedTo, obj.ID)
	if owner == "" {
		owner = fallback
	}
	if !sameHost(owner, obj.ID) {
		return "", fmt.Errorf("federation: video %s is not attributed to an actor on its origin", obj.ID)
	}
	if owner != signerActorURL {
		// The signer was cached when its signature was verified; any other
		// actor has to be resolved.
		if _, err := s.resolveRemoteActor(ctx, owner); err != nil {
			return "", err
		}
	}
	return owner, nil
}

// hasAcceptedFollowEdge consults the ingestion gate (remote-content §2): by
// default the repository's accepted remote_channel_follows edges; a wired
// FollowEdgeChecker (tests) overrides it.
//
// Following an INSTANCE (0166) asks for everything it announces, whichever of
// its actors signs the activity — PeerTube's Announce comes from its
// Application actor, its Update from the video's account — so an accepted
// instance follow of the actor's host opens the gate too, except for an actor
// an admin blocked instance-wide.
func (s *Service) hasAcceptedFollowEdge(ctx context.Context, remoteActorURL string) (bool, error) {
	var ok bool
	var err error
	if s.edges != nil {
		ok, err = s.edges.HasAcceptedFollow(ctx, remoteActorURL)
	} else {
		ok, err = s.repo.HasAcceptedRemoteChannelFollow(ctx, remoteActorURL)
	}
	if err != nil || ok || s.inst == nil {
		return ok, err
	}
	if blocked, err := s.repo.IsRemoteActorBlockedInstanceWide(ctx, remoteActorURL); err != nil || blocked {
		return false, err
	}
	return s.inst.HasAcceptedInstanceFollowingForHost(ctx, hostOf(remoteActorURL))
}

// storeRemoteVideo bounds the object's fields, upserts it by object_url
// (idempotent), and best-effort caches its thumbnail. It returns the stored
// row so search-initiated resolution (config-parity W13) can surface the video
// by id; the inbox callers ignore it.
func (s *Service) storeRemoteVideo(ctx context.Context, ownerActorURL string, obj apVideoObject) (sqlcgen.UpsertRemoteVideoRow, error) {
	row, err := s.repo.UpsertRemoteVideo(ctx, remoteVideoParams(ownerActorURL, obj))
	if err != nil {
		return sqlcgen.UpsertRemoteVideoRow{}, err
	}
	// Best-effort poster cache (§5): failure must never fail ingestion, and an
	// already-cached thumbnail is kept.
	if row.ThumbnailKey == nil {
		s.cacheRemoteThumbnail(ctx, row.ID, iconURL(obj.Icon))
	}
	return row, nil
}

// updateHeldRemoteVideo is storeRemoteVideo for an edit of a held video: the
// same fields, UPDATE only. A row the origin's Delete removed since the caller
// looked it up stays deleted.
func (s *Service) updateHeldRemoteVideo(ctx context.Context, ownerActorURL string, obj apVideoObject) error {
	p := remoteVideoParams(ownerActorURL, obj)
	row, err := s.repo.UpdateRemoteVideo(ctx, sqlcgen.UpdateRemoteVideoParams{
		ObjectUrl: p.ObjectUrl, RemoteActorUrl: p.RemoteActorUrl, Title: p.Title, Description: p.Description,
		DurationSeconds: p.DurationSeconds, PublishedAt: p.PublishedAt, WatchUrl: p.WatchUrl, StreamUrl: p.StreamUrl,
		IsSensitive: p.IsSensitive, SensitiveFlags: p.SensitiveFlags,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil && row.ThumbnailKey == nil {
		s.cacheRemoteThumbnail(ctx, row.ID, iconURL(obj.Icon))
	}
	return err
}

// remoteVideoParams bounds a video object's fields into its stored row.
func remoteVideoParams(ownerActorURL string, obj apVideoObject) sqlcgen.UpsertRemoteVideoParams {
	watchURL, streamURL := videoLinks(obj.URL)
	if watchURL == "" {
		watchURL = obj.ID
	}
	var published pgtype.Timestamptz
	if t, err := time.Parse(time.RFC3339, obj.Published); err == nil {
		published = pgtype.Timestamptz{Time: t, Valid: true}
	}
	return sqlcgen.UpsertRemoteVideoParams{
		ObjectUrl:       obj.ID,
		RemoteActorUrl:  ownerActorURL,
		Title:           truncate(obj.Name, maxRemoteTitleLen),
		Description:     truncate(obj.Content, maxRemoteDescriptionLen),
		DurationSeconds: parseISODurationSeconds(obj.Duration),
		PublishedAt:     published,
		WatchUrl:        watchURL,
		StreamUrl:       streamURL,
		IsSensitive:     apSensitive(obj.Sensitive),
		SensitiveFlags:  apSensitiveFlags(obj.Tag, apSensitive(obj.Sensitive)),
	}
}

// fetchVideoObject GETs and parses an announced object document through the
// SSRF guard, bounded to maxObjectBytes.
func (s *Service) fetchVideoObject(ctx context.Context, objectURL string) (apVideoObject, error) {
	guard := s.fetchGuard()
	target, err := s.validateFetchURL(objectURL)
	if err != nil {
		return apVideoObject{}, fmt.Errorf("federation: unsafe object URL: %w", err)
	}
	client := s.remoteClient(guard)
	req, err := http.NewRequestWithContext(withSameHostRedirects(ctx), http.MethodGet, target.String(), nil)
	if err != nil {
		return apVideoObject{}, err
	}
	req.Header.Set("Accept", "application/activity+json")
	resp, err := client.Do(req)
	if err != nil {
		return apVideoObject{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return apVideoObject{}, fmt.Errorf("federation: object fetch returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxObjectBytes))
	if err != nil {
		return apVideoObject{}, err
	}
	var obj apVideoObject
	if err := json.Unmarshal(body, &obj); err != nil {
		return apVideoObject{}, fmt.Errorf("federation: parse object: %w", err)
	}
	return obj, nil
}

// Remote posters are normalised inline on the delivery's goroutine, so the
// normalise is bounded tightly: at most remoteThumbGateSize at once (the rest
// keep the original, never wait) and remoteThumbWait for the shared budget.
// Vars so tests can fill the gate or shorten the wait.
const remoteThumbGateSize = 2

var (
	remoteThumbGate = imagenorm.NewGate(remoteThumbGateSize)
	remoteThumbWait = 2 * time.Second
)

// cacheRemoteThumbnail fetches the object's poster through the SSRF guard
// (capped at maxThumbnailBytes), stores it at remote-thumbnails/<id>.jpg, and
// records the key. Strictly best-effort: any failure leaves the video without a
// cached preview (the card shows the no-preview fallback).
func (s *Service) cacheRemoteThumbnail(ctx context.Context, videoID uuid.UUID, thumbURL string) {
	if s.media == nil || thumbURL == "" {
		return
	}
	guard := s.fetchGuard()
	target, err := guard.ValidateURL(thumbURL)
	if err != nil {
		return
	}
	// A poster may live on another host than the video (a CDN), but never on a
	// blocked one; redirects are held to the same rule by remoteClient.
	if blocked, err := s.hostBlocked(ctx, target); err != nil || blocked {
		return
	}
	client := s.remoteClient(guard)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "image/") {
		return
	}
	// Read one byte past the cap to detect an oversized poster and skip it.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxThumbnailBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxThumbnailBytes {
		return
	}
	// Bound the stored poster's pixel size. This runs on the delivery's own
	// goroutine, so it must not queue behind the shared decode budget: a small
	// dedicated gate admits at most remoteThumbGateSize at once and a full gate
	// keeps the bytes as fetched immediately, and the wait for the budget is
	// short. Any normalise failure stores the bytes as fetched: it must never
	// cost the video its preview. The key and the served content type are
	// unchanged.
	data = imagenorm.BestEffortWith(ctx, imagenorm.Poster, data, ".jpg", "image/jpeg",
		imagenorm.Options{Wait: remoteThumbWait, Gate: remoteThumbGate}).Data
	key := "remote-thumbnails/" + videoID.String() + ".jpg"
	if _, err := s.media.Put(ctx, key, bytes.NewReader(data)); err != nil {
		return
	}
	_ = s.repo.SetRemoteVideoThumbnail(ctx, sqlcgen.SetRemoteVideoThumbnailParams{
		ID:           videoID,
		ThumbnailKey: &key,
	})
}

// signerDomainBlocked reports whether the signer's origin host is on the admin
// instance blocklist (remote-content §8) — checked after signature verification,
// before any dispatch.
func (s *Service) signerDomainBlocked(ctx context.Context, signerActorURL string) (bool, error) {
	host := hostOf(signerActorURL)
	if host == "" {
		return false, nil
	}
	return s.repo.IsInstanceBlocked(ctx, host)
}

// --- small parsing helpers -------------------------------------------------

// hostOf returns the lowercased host (incl. port) of a URL, or "".
func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// sameHost reports whether two URLs share a (non-empty) host.
func sameHost(a, b string) bool {
	ha, hb := hostOf(a), hostOf(b)
	return ha != "" && ha == hb
}

// truncate bounds s to at most max runes (never rejecting on length, per §1).
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// attributedToIncludes reports whether the attributedTo field (a string, an
// object with an id, or an array of those) names the given actor URL.
func attributedToIncludes(raw json.RawMessage, actorURL string) bool {
	for _, a := range attributedActors(raw) {
		if a == actorURL {
			return true
		}
	}
	return false
}

// firstAttributedTo returns the first attributed actor URL, or "".
func firstAttributedTo(raw json.RawMessage) string {
	if actors := attributedActors(raw); len(actors) > 0 {
		return actors[0]
	}
	return ""
}

// attributedChannel returns the Group an AS attributedTo value names on the
// object's own host, or "". Only typed entries can say so — PeerTube's
// [Person, Group], vidra's [Group, Person] — and a Group on any other host is
// not this object's channel, whatever the object claims.
func attributedChannel(raw json.RawMessage, objectID string) string {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		entries = []json.RawMessage{raw}
	}
	for _, entry := range entries {
		var actor struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		if json.Unmarshal(entry, &actor) == nil && actor.Type == "Group" && sameHost(actor.ID, objectID) {
			return actor.ID
		}
	}
	return ""
}

// attributedActors flattens an AS attributedTo value into actor URLs.
func attributedActors(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if one == "" {
			return nil
		}
		return []string{one}
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.ID != "" {
		return []string{obj.ID}
	}
	var many []json.RawMessage
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil
	}
	var out []string
	for _, m := range many {
		out = append(out, attributedActors(m)...)
	}
	return out
}

// videoLinks extracts the human watch page URL and the best playable stream URL
// from an AS Video `url` value (§1): prefer an HLS application/x-mpegURL link,
// else a direct video/* link, else no stream URL. A plain string url is the
// watch page.
func videoLinks(raw json.RawMessage) (watchURL string, streamURL *string) {
	if len(raw) == 0 {
		return "", nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return one, nil
	}
	type apLink struct {
		Href      string `json:"href"`
		MediaType string `json:"mediaType"`
	}
	var links []apLink
	var single apLink
	if err := json.Unmarshal(raw, &links); err != nil {
		if err := json.Unmarshal(raw, &single); err != nil {
			return "", nil
		}
		links = []apLink{single}
	}
	var hls, direct string
	for _, l := range links {
		if l.Href == "" {
			continue
		}
		switch {
		case l.MediaType == "application/x-mpegURL" && hls == "":
			hls = l.Href
		case strings.HasPrefix(l.MediaType, "video/") && direct == "":
			direct = l.Href
		case l.MediaType == "text/html" && watchURL == "":
			watchURL = l.Href
		}
	}
	stream := hls
	if stream == "" {
		stream = direct
	}
	if stream == "" {
		return watchURL, nil
	}
	return watchURL, &stream
}

// iconURL extracts the first usable image URL from an AS `icon` value (a
// string, an Image object, or an array of those).
func iconURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return one
	}
	var obj struct {
		URL json.RawMessage `json:"url"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj.URL) > 0 {
		var u string
		if err := json.Unmarshal(obj.URL, &u); err == nil {
			return u
		}
		var link struct {
			Href string `json:"href"`
		}
		if err := json.Unmarshal(obj.URL, &link); err == nil {
			return link.Href
		}
		return ""
	}
	var many []json.RawMessage
	if err := json.Unmarshal(raw, &many); err != nil {
		return ""
	}
	for _, m := range many {
		if u := iconURL(m); u != "" {
			return u
		}
	}
	return ""
}

// parseISODurationSeconds parses an xsd:duration ("PT1H2M3S", PeerTube sends
// "PT123S") into whole seconds. Unknown/invalid forms → nil.
func parseISODurationSeconds(s string) *int32 {
	s = strings.TrimSpace(strings.ToUpper(s))
	if !strings.HasPrefix(s, "PT") || len(s) <= 2 {
		return nil
	}
	rest := s[2:]
	var total int64
	num := ""
	for _, r := range rest {
		switch {
		case r >= '0' && r <= '9':
			num += string(r)
		case r == 'H' || r == 'M' || r == 'S':
			if num == "" {
				return nil
			}
			n, err := strconv.ParseInt(num, 10, 64)
			if err != nil {
				return nil
			}
			switch r {
			case 'H':
				total += n * 3600
			case 'M':
				total += n * 60
			case 'S':
				total += n
			}
			num = ""
		default:
			return nil // fractional or unexpected component → treat as unknown
		}
	}
	if num != "" || total <= 0 || total > int64(^uint32(0)>>1) {
		return nil
	}
	out := int32(total)
	return &out
}
