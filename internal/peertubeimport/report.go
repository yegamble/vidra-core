package peertubeimport

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Entity kinds — the stable ledger entity_kind values and the report's per-kind
// keys. They also name what a --dry-run plan counts.
const (
	// KindCategoryTaxonomy is the INSTANCE's category list, not an entity of the
	// catalogue: at most one per run, and 0 for the great majority of sources,
	// which offer the stock taxonomy and need no override written.
	KindCategoryTaxonomy = "category_taxonomy"
	KindUser             = "user"
	KindChannel          = "channel"
	KindVideo            = "video"
	KindVideoFile        = "video_file"
	KindHLSPlaylist      = "hls_playlist"
	// KindThumbnail / KindStoryboard count VIDEOS whose poster and seek-preview
	// sprite sheet were carried — one source row each per video, which is what
	// the source reads already reduce to. They are two kinds rather than one for
	// the same reason avatars and banners are: they answer different questions
	// ("did the posters come across?" is the one an operator asks first) and a
	// source with no storyboards at all must not dilute the poster count.
	KindThumbnail    = "thumbnail"
	KindStoryboard   = "storyboard"
	KindCaption      = "caption"
	KindTag          = "tag"
	KindComment      = "comment"
	KindPlaylist     = "playlist"
	KindPlaylistItem = "playlist_item"
	KindFollow       = "follow"
	// KindRemoteFollower: remote actors' accepted follows of a local channel. An
	// ACCOUNT target is Unsupported (followers are per channel here).
	KindRemoteFollower = "remote_follower"
	KindWatchHistory   = "watch_history"
	// KindViewCount counts VIDEOS whose view total was carried, not views. One
	// source video contributes at most one to it per run, and contributes nothing
	// on a run where its total has not moved.
	KindViewCount = "view_count"
	// KindVideoOriginalDate counts VIDEOS whose originally_published_at was
	// carried. It is a kind of its own rather than part of KindVideo because it
	// is a BACKFILL: the videos it exists for are the ones an earlier release
	// already imported, which are 'done' under KindVideo and will never be
	// visited by the video pass again. Like KindViewCount it counts only the
	// videos that HAD something to carry — a source video with no original date
	// contributes nothing to any column, because there is no data there.
	KindVideoOriginalDate    = "video_original_date"
	KindVideoPublicationDate = "video_publication_date"
	// KindUserSuspension counts USERS whose source suspension (user.blocked) was
	// carried onto users.is_active; KindVideoSensitive counts VIDEOS the source
	// flagged nsfw. Both count only what was CARRIED, never the whole family:
	// "412 users imported" does not answer "how many arrived locked out?", which
	// is the question asked before anybody is told their account is ready.
	KindUserSensitivePolicy = "user_sensitive_policy"
	KindVideoCommentPolicy  = "video_comment_policy"
	KindUserSuspension      = "user_suspension"
	// KindUserMFAHold counts USERS imported inactive because the source has TOTP
	// enrolled for them (user.otpSecret) and the secret cannot be carried. An
	// administrator reactivates each one once the person can re-enroll here.
	// A user who is also suspended is counted as a suspension only.
	KindUserMFAHold    = "user_mfa_hold"
	KindVideoSensitive = "video_sensitive"
	// KindUserQuotaUnlimited counts USERS the import CREATED and therefore gave
	// an unlimited storage quota (users.storage_quota_bytes = 0). It is a kind of
	// its own because it is the one place the tool decides a policy on the
	// operator's behalf: a migrated creator's back-catalogue is already stored,
	// usage is recomputed live from video_files, and on the shipped
	// INSTANCE_DEFAULT_QUOTA_BYTES anyone with a catalogue over it would be past
	// their quota the instant the import commits. The operator has to be able to
	// see how many accounts that was before deciding whether to set quotas.
	KindUserQuotaUnlimited = "user_quota_unlimited"
	// KindVideoBlock counts VIDEOS the source had BLACKLISTED — moderator-removed
	// there, and carried into video_blocks so they are removed here too. Like the
	// two above it counts only what was carried, and it is a kind of its own
	// because "how many of the videos I just imported arrived taken down?" is the
	// question an operator answers before announcing the new instance, and it is
	// unanswerable from the video count.
	KindVideoBlock = "video_block"
	KindChapter    = "chapter"
	KindRating     = "rating"
	KindRendition  = "rendition"
	// KindActorAvatar / KindActorBanner count the source's actorImage rows,
	// split by which slot they fill. They are two kinds rather than one so the
	// report answers the question an operator actually asks after a migration —
	// "did the avatars come across?" — without the banners diluting the count.
	KindActorAvatar = "actor_avatar"
	KindActorBanner = "actor_banner"
	// KindVideoNoMedia counts VIDEOS a media-carrying run lands with NOTHING to
	// play: no web-video file and no streaming playlist. It is the only counter
	// here that reports an ABSENCE, and it exists because the absence is otherwise
	// invisible — such a video is inserted, counted under KindVideo as imported,
	// and discovered when somebody presses play.
	//
	// It is common rather than exotic. On an HLS-only PeerTube — a normal
	// configuration — no "videoFile" row is bound to the video at all (the
	// renditions hang off the streaming playlist), and copy mode carries no
	// playlist, so EVERY video on such a source arrives empty under the shipped
	// default. A metadata-only run (media mode none, or no destination store) is
	// not counted: nothing to play is what was asked for there, and restating the
	// mode as a scare number would train operators to ignore this.
	KindVideoNoMedia = "video_no_media"
)

// orderedKinds is the stable order entities are imported and reported in
// (parents before children).
var orderedKinds = []string{
	KindCategoryTaxonomy,
	KindUser, KindUserSensitivePolicy, KindUserSuspension, KindUserMFAHold, KindUserQuotaUnlimited, KindChannel, KindActorAvatar, KindActorBanner,
	KindVideo, KindVideoCommentPolicy, KindVideoSensitive, KindVideoBlock, KindVideoFile,
	KindHLSPlaylist, KindVideoNoMedia, KindThumbnail, KindStoryboard, KindCaption, KindTag, KindViewCount,
	KindVideoOriginalDate, KindVideoPublicationDate, KindChapter, KindRating, KindRendition, KindComment,
	KindPlaylist, KindPlaylistItem, KindFollow, KindRemoteFollower, KindWatchHistory,
}

// Counts tallies one entity kind's outcome. Planned is what a dry-run found;
// Imported/Updated/Skipped/Failed/Unsupported are the run's per-row results.
type Counts struct {
	Planned  int `json:"planned"`
	Imported int `json:"imported"`
	// Updated counts rows that ALREADY EXISTED and were changed to match the
	// source — only ever non-zero under --source-authoritative, and the number an
	// operator running that mode actually needs: "imported" answers what came
	// across, this answers what this run altered on an instance that was already
	// live. It is deliberately a separate counter and not folded into Imported,
	// because "0 imported, 4,113 updated" and "4,113 imported" describe very
	// different runs.
	Updated     int `json:"updated"`
	Skipped     int `json:"skipped"`
	Failed      int `json:"failed"`
	Unsupported int `json:"unsupported"`
	// MissingSource is a subset of Failed: artwork absent from the source
	// filesystem whose HTTP fallback returned 404/410. It remains retryable.
	MissingSource int `json:"missing_source,omitempty"`
	// waiting is the subset of Skipped held back by awaitParent this run. It is
	// unexported on purpose: the counts are an API contract, and this is surfaced
	// as a report note instead (noteWaiting).
	waiting int
}

// Report is the machine-readable summary of a plan (dry-run) or a run. It is the
// JSON persisted to peertube_import_runs.progress and returned by the admin API.
// It carries NO secrets — only counts, the detected version, and safe conflict
// notes.
type Report struct {
	onProgress     func(*Report) // Run-only observer; invoked under the current media pass's counter lock.
	SourceVersion  int           `json:"source_version"`
	DryRun         bool          `json:"dry_run"`
	ConflictPolicy string        `json:"conflict_policy"`
	// SourceAuthoritative records which side won on this run. It is on the report
	// rather than only on the run row because the report is what gets read months
	// later when somebody asks why a title changed.
	SourceAuthoritative bool `json:"source_authoritative"`
	// SourceNewestVideoAt is when the newest local video in the source was
	// created, as this run read it. The source is often a restored copy of the
	// live database, and a copy does not move: "imported 0" beside a date days
	// old says the copy needs refreshing, which the counts alone cannot.
	SourceNewestVideoAt *time.Time         `json:"source_newest_video_at,omitempty"`
	Entities            map[string]*Counts `json:"entities"`
	// Deferred lists entity families the importer intentionally does not migrate
	// in this version (e.g. HLS renditions, moderation state), so the operator
	// knows what to reconcile by hand.
	Deferred []string `json:"deferred,omitempty"`
	// Conflicts holds safe, human-readable notes about collisions the policy
	// resolved (renamed/skipped/merged). Never PII beyond the identifier involved.
	Conflicts []string `json:"conflicts,omitempty"`
	// edgeCopiesLeft counts videos noteEdgeCopiesLeft was called for; the
	// operator reads it as a line in Deferred.
	edgeCopiesLeft int
}

// NewReport builds an empty report with every entity kind initialised (so the
// JSON shape is stable for the frontend contract).
func NewReport(dryRun bool, policy ConflictPolicy, sourceAuthoritative bool) *Report {
	r := &Report{
		DryRun:              dryRun,
		ConflictPolicy:      policy.String(),
		SourceAuthoritative: sourceAuthoritative,
		Entities:            make(map[string]*Counts, len(orderedKinds)),
	}
	for _, k := range orderedKinds {
		r.Entities[k] = &Counts{}
	}
	return r
}

// noteSourceVideos records how new the source is from its local video list.
func (r *Report) noteSourceVideos(videos []SourceVideo) {
	for _, v := range videos {
		if r.SourceNewestVideoAt == nil || v.CreatedAt.After(*r.SourceNewestVideoAt) {
			at := v.CreatedAt
			r.SourceNewestVideoAt = &at
		}
	}
}

// count returns the counter for a kind, creating it if absent.
func (r *Report) count(kind string) *Counts {
	c := r.Entities[kind]
	if c == nil {
		c = &Counts{}
		r.Entities[kind] = c
	}
	return c
}

// Total sums a field across all entity kinds.
func (r *Report) totals() Counts {
	var t Counts
	for _, c := range r.Entities {
		t.Planned += c.Planned
		t.Imported += c.Imported
		t.Updated += c.Updated
		t.Skipped += c.Skipped
		t.Failed += c.Failed
		t.Unsupported += c.Unsupported
	}
	return t
}

// Summary renders a SAFE one-line tally for audit events + logs (no secrets,
// only counts). Suitable as an audit reason.
func (r *Report) Summary() string {
	t := r.totals()
	kind := "run"
	if r.DryRun {
		kind = "dry-run"
	}
	if r.SourceAuthoritative {
		kind += " source-authoritative"
	}
	return fmt.Sprintf("%s v%d policy=%s planned=%d imported=%d updated=%d skipped=%d failed=%d",
		kind, r.SourceVersion, r.ConflictPolicy, t.Planned, t.Imported, t.Updated, t.Skipped, t.Failed)
}

// addConflict records a safe conflict note (capped to keep the JSON bounded).
func (r *Report) addConflict(note string) {
	const maxConflicts = 500
	if len(r.Conflicts) < maxConflicts {
		r.Conflicts = append(r.Conflicts, note)
	}
}

// edgeCopiesLeftNote follows the count in the one Deferred line about videos a
// re-sync withdrew without being able to purge every copy. It says what may be
// left and what to do about it, because a count alone is not actionable.
const edgeCopiesLeftNote = " video(s) still have copies at the CDN edge that this import could not name to purge: for a withdrawn video, stream segments the destination media store could not list in full and, where a read failed, also the versioned poster and derived downloads; for a video whose downloads were closed, the per-rendition download URLs. They are served until the edge's cache lifetime ends; purge them at the CDN (the warnings logged with video_id say which videos)"

// noteEdgeCopiesLeft counts one more such video. One line whose count grows,
// not a line per video: a source that takes a thousand videos private must not
// bury the rest of the report. It is in Deferred because that is the list of
// what the operator still has to reconcile by hand.
func (r *Report) noteEdgeCopiesLeft() {
	r.edgeCopiesLeft++
	line := strconv.Itoa(r.edgeCopiesLeft) + edgeCopiesLeftNote
	for i, d := range r.Deferred {
		if strings.HasSuffix(d, edgeCopiesLeftNote) {
			r.Deferred[i] = line
			return
		}
	}
	r.Deferred = append(r.Deferred, line)
}

func notePolicyFallback(r *Report, kind, note string) {
	r.count(kind).Unsupported++
	for _, existing := range r.Deferred {
		if existing == note {
			return
		}
	}
	r.Deferred = append(r.Deferred, note)
}
func noteUserPolicy(r *Report, u SourceUser) {
	if _, lossy := mapSensitivePolicy(u); lossy {
		notePolicyFallback(r, KindUserSensitivePolicy, "granular or unknown sensitive-content preferences map conservatively to hide; category-specific preference parity requires reconciliation")
	}
}
func noteVideoPolicy(r *Report, v SourceVideo) {
	if v.CommentsPolicy != nil && *v.CommentsPolicy != 1 && *v.CommentsPolicy != 2 {
		notePolicyFallback(r, KindVideoCommentPolicy, "approval-only or unknown source comment policies map to disabled; no native comment-approval queue is imported")
	}
}

// publishProgress gives observers an immutable snapshot. Parallel media passes
// must hold their counter lock through this call; no goroutine reads the live
// report concurrently, and a retained snapshot cannot change under its reader.
func (r *Report) publishProgress() {
	if r.onProgress == nil {
		return
	}
	snapshot := *r
	snapshot.onProgress = nil
	snapshot.Entities = make(map[string]*Counts, len(r.Entities))
	for kind, counts := range r.Entities {
		copy := *counts
		snapshot.Entities[kind] = &copy
	}
	snapshot.Deferred = append([]string(nil), r.Deferred...)
	snapshot.Conflicts = append([]string(nil), r.Conflicts...)
	r.onProgress(&snapshot)
}
