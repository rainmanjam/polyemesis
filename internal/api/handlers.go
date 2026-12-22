package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rainmanjam/polyemesis/internal/auth"
	"github.com/rainmanjam/polyemesis/internal/automod"
	"github.com/rainmanjam/polyemesis/internal/chat"
	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/engine"
	"github.com/rainmanjam/polyemesis/internal/ffmpeg"
	"github.com/rainmanjam/polyemesis/internal/logtz"
	"github.com/rainmanjam/polyemesis/internal/metrics"
	"github.com/rainmanjam/polyemesis/internal/oauth"
	"github.com/rainmanjam/polyemesis/internal/platform"
	"github.com/rainmanjam/polyemesis/internal/routing"
	"github.com/rainmanjam/polyemesis/internal/services"
	"github.com/rainmanjam/polyemesis/internal/srtla"
	"github.com/rainmanjam/polyemesis/internal/srtserver"
	"github.com/rainmanjam/polyemesis/internal/startupenv"
	"github.com/rainmanjam/polyemesis/internal/supervisor"
)

// reconcileDestination is the subject reconcileNow reports in its warning.
const reconcileDestination = "the destination"

// -------------------------------------------------------------- setup & auth

func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	has, err := s.store.HasUser()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// sources is the second thing a browser needs before it can decide what to
	// render, and this is the one endpoint it can ask before signing in.
	//
	// An install with no programme is a NORMAL state, not a failure: nothing is
	// running, so the live endpoints answer with empty snapshots that look
	// exactly like a broadcast that has not started. Only the count separates
	// "nothing is on air" from "there is nothing to put on air", and only the
	// second one has an answer the operator can act on.
	//
	// A count that cannot be read is reported as absent rather than as zero,
	// because zero is the value the empty state keys off and inventing it from
	// a failed query would send a working install to the wrong screen.
	body := map[string]any{
		"needsSetup":       !has,
		"minPasswordChars": db.MinPasswordLength,
	}
	if n, err := s.store.CountSources(); err == nil {
		body["sources"] = n
	} else {
		s.log.Warn("cannot count sources for the setup status", "err", err)
	}
	writeJSON(w, http.StatusOK, body)
}

// handleSetup creates the admin account on a fresh install.
//
// UNAUTHENTICATED BY NECESSITY -- there is no account to authenticate against
// yet -- SO IT ASKS FOR THE NEXT BEST THING: proof the caller can read this
// box. GET /setup advertises needsSetup to anyone who asks, and install.sh
// starts the service and opens the firewall before the operator has a browser
// open, so on a fresh install the first stranger to reach the port used to
// become the admin. CreateUser's WHERE NOT EXISTS only decided WHO won that
// race; it never stopped a stranger winning it.
//
// The setup code closes it. It is minted at boot while no admin exists,
// written 0600 to <dataDir>/setup-code and printed once in the startup banner,
// so it reaches exactly the people who can read the box's files or its log --
// the same bar -reset-admin sets. It is consumed the moment the admin exists.
//
// THROTTLED AS WELL, and EVERY ATTEMPT IS COUNTED, not only the failures, which
// is the one place this differs from the login throttle. There is exactly one
// attempt in the life of an install that is supposed to succeed; a second POST
// arriving from the same address is either a retry of a request that already
// worked or somebody guessing at the code, and neither needs to be fast. Five
// free attempts, then a doubling delay to a five-minute ceiling, per address.
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	// Before the body is read and long before CreateUser pays for a bcrypt
	// hash, for the same reason the login throttle sits where it does.
	ip := auth.ClientIP(r, s.proxies)
	if wait := s.setups.Try(ip); wait > 0 {
		s.log.Warn("throttled setup attempt", "remote", ip, "retryAfter", wait)
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "too many setup attempts, try again later")
		return
	}
	s.setups.Fail(ip)

	var req struct {
		Username  string `json:"username"`
		Password  string `json:"password"`
		SetupCode string `json:"setupCode"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Username) == "" {
		req.Username = "admin"
	}

	// Already claimed is its own answer, ahead of the code: the code is gone by
	// then, and "wrong code" would send a returning operator hunting for a file
	// that no longer exists instead of to the sign-in form.
	if has, err := s.store.HasUser(); err != nil {
		writeStoreError(w, err)
		return
	} else if has {
		writeError(w, http.StatusConflict, "setup is already complete; sign in instead")
		return
	}
	if !s.setupCode.Pending() {
		// Only a server built without a code gets here with no admin. Refusing
		// is the safe reading of that: an install that cannot check the code
		// must not stop asking for it.
		writeError(w, http.StatusServiceUnavailable,
			"this server has no setup code; restart it to generate one")
		return
	}
	if !s.setupCode.Matches(req.SetupCode) {
		s.log.Warn("setup attempt with a wrong or missing setup code", "remote", ip)
		writeError(w, http.StatusForbidden, "the setup code is missing or wrong; it is printed in the "+
			"server log at startup and saved in the file "+auth.SetupCodeFile+" in the data directory")
		return
	}

	// CreateUser refuses to run twice, so two requests that both carried the
	// right code still produce one admin.
	user, err := s.store.CreateUser(req.Username, req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.setupCode.Consume(); err != nil {
		// The code already stopped matching; only the file is left, and the
		// next boot removes it because by then there is a user.
		s.log.Warn("could not remove the used setup code file", "path", s.setupCode.Path(), "err", err)
	}
	// The operator who just configured this install is not a suspect. Their
	// own address starts clean, so a browser that reloads onto the login form
	// and mistypes a password is not already partway into a penalty.
	s.setups.Succeed(ip)

	token, err := s.sessions.Issue(user.ID, user.Username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.sessions.SetSession(w, r, token); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"username": user.Username})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	// Checked before the body is read and long before bcrypt runs: the point
	// of the throttle is that a guess must not cost us a password hash.
	ip := auth.ClientIP(r, s.proxies)
	if wait := s.logins.Try(ip); wait > 0 {
		s.log.Warn("throttled login", "remote", ip, "retryAfter", wait)
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeError(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		// Try has already spent a token from the budget every address shares,
		// so the sender is charged too: otherwise one client could drain that
		// budget with junk and never be slowed itself.
		wait := s.logins.Fail(ip)
		s.log.Warn("unreadable login request", "remote", ip, "penalty", wait)
		return
	}

	user, err := s.store.GetUser()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// One message for both wrong-user and wrong-password: no username oracle.
	// The hash is checked before the username is looked at, so both take as
	// long; `||` would skip it for a wrong name. A throttled request never gets
	// this far.
	passwordOK := user.CheckPassword(req.Password)
	if user.Username != req.Username || !passwordOK {
		wait := s.logins.Fail(ip)
		s.log.Warn("failed login", "username", req.Username, "remote", ip, "penalty", wait)
		// Only once the throttle has started imposing a delay, which is exactly
		// when this address has spent its free allowance. A first mistyped
		// password is not an incident, and an alert that fires on one is an
		// alert the operator mutes before the first real attack. The throttled
		// branch above raises nothing at all: it answers before the password is
		// read, so publishing there would let an attacker set the event rate.
		if wait > 0 {
			s.publishAudit(auditLoginFailed(ip, s.logins.Failures(ip)))
		}
		writeError(w, http.StatusUnauthorized, "incorrect username or password")
		return
	}
	// Read BEFORE Succeed clears the counter. "Somebody signed in after nine
	// rejections from this address" is the one message here that means the
	// guessing worked, and one line later there is nothing left to read it from.
	failuresBefore := s.logins.Failures(ip)
	s.logins.Succeed(ip)

	token, err := s.sessions.Issue(user.ID, user.Username)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.sessions.SetSession(w, r, token); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// After the session exists, not after the password checked out. A correct
	// password that could not be turned into a session is not somebody being
	// signed in, and reporting it as one would send the operator hunting for a
	// session that never existed.
	s.publishAudit(auditLoginSucceeded(ip, failuresBefore))
	writeJSON(w, http.StatusOK, map[string]any{"username": user.Username})
}

// handleLogout ends the operator's sessions, not only this browser's cookie.
//
// A session is a stateless JWT valid for a week, so clearing the cookie used
// to be all sign-out did: a copied cookie -- from a shared machine, a proxy
// log, a browser profile someone else can open -- went on working for the
// rest of the seven days, and the /ws and /events sockets it opened stayed
// open. Moving the user's token epoch is the one revocation the session
// already honours (checkEpoch, and the socket heartbeat in ws.go and
// events.go), so it is what signing out now does.
//
// THAT ENDS EVERY SESSION OF THIS USER, every browser and phone, exactly as a
// password change does. The other tabs get the 401 they already handle as
// "session ended". API tokens, the Stream Deck, the OBS script and MCP
// clients are not sessions and are untouched.
//
// A BEARER TOKEN DOES NOT SIGN ANYONE OUT. It reaches this route (the route
// takes any admin principal), but a token's caller is a script, and a script
// that "logs out" must not end the operator's browser sessions. For it this
// stays what it always was: a cookie clear that clears nothing.
//
// A failed bump is a failed sign-out, and is not reported as a success.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if p, ok := principalFrom(r.Context()); ok && p.token == nil && p.userID != 0 {
		if err := s.store.BumpTokenEpoch(p.userID); err != nil {
			s.log.Error("sign-out could not end the session", "err", err)
			writeError(w, http.StatusInternalServerError, "could not end the session; try again")
			return
		}
	}
	s.sessions.ClearSession(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed out"})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := principalFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	if p.token == nil {
		writeJSON(w, http.StatusOK, map[string]any{"username": p.username, "auth": "session"})
		return
	}
	// A token acts as the admin, so report the admin's name rather than
	// leaving a scripted caller guessing whose install it is talking to.
	username := ""
	if u, err := s.store.GetUser(); err == nil {
		username = u.Username
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username": username, "auth": "token", "tokenName": p.token.Name,
	})
}

// tourState is the body both tour handlers return, so a caller that just wrote
// does not have to re-read to learn what the state now is.
type tourState struct {
	Completed bool `json:"completed"`
	// Unix seconds, 0 when the tour has never been finished or dismissed. The
	// zero is carried rather than omitted: a client that special-cased a missing
	// field would be reading the same thing twice.
	CompletedAt int64 `json:"completedAt"`
}

// handleTourState answers whether the onboarding tour should still be offered.
//
// It resolves the SINGLE admin account rather than the calling principal, which
// is not a shortcut -- this product has exactly one user row, enforced by
// CreateUser's WHERE NOT EXISTS, and a token principal has no user of its own to
// ask about. handleMe already resolves the admin the same way for the same
// reason.
//
// A GET on an install that has not completed first-run setup answers 404 rather
// than inventing a "not completed": there is nobody yet whose tour this would
// be, and 200 with a plausible-looking body is how a client comes to believe an
// unconfigured install is a configured one.
func (s *Server) handleTourState(w http.ResponseWriter, r *http.Request) {
	u, err := s.store.GetUser()
	if err != nil {
		writeError(w, http.StatusNotFound, "no admin user configured")
		return
	}
	at, err := s.store.TourCompletedAt(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tourState{Completed: at > 0, CompletedAt: at})
}

// handleTourComplete records that the tour has been finished or dismissed.
//
// IDEMPOTENT, and deliberately not a toggle. The UI calls it when the operator
// finishes the tour and again when they dismiss the offer, and the two can race
// -- clicking "done" on the last step also destroys the popover, which is the
// same path a dismissal takes. A toggle would make the second call undo the
// first and the offer would come back on the next page load.
//
// The FIRST completion wins, so the timestamp answers "when did this operator
// first stop needing the tour" rather than "when did they last replay it".
func (s *Server) handleTourComplete(w http.ResponseWriter, r *http.Request) {
	u, err := s.store.GetUser()
	if err != nil {
		writeError(w, http.StatusNotFound, "no admin user configured")
		return
	}
	at, err := s.store.TourCompletedAt(u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if at == 0 {
		at = time.Now().Unix()
		if err := s.store.SetTourCompleted(u.ID, time.Unix(at, 0)); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, tourState{Completed: true, CompletedAt: at})
}

// handleChangePassword replaces the admin password.
//
// A PASSWORD CHANGE IS AN INCIDENT-RESPONSE GESTURE AND IT WAS ONLY HALF OF
// ONE. SetPassword bumps users.token_epoch, which refuses every session token
// issued before this moment. API tokens are resolved by hash alone and carry no
// epoch, so an admin token copied out of this install before an incident kept
// working afterwards -- and nothing said so at the moment the operator was
// making exactly that decision.
//
// REVOCATION IS OFFERED, NOT FORCED, and this is the judgement call. The same
// route serves two intents that the request cannot tell apart: a routine
// rotation, where destroying the token in somebody's CI runner is an outage
// nobody asked for, and a suspected compromise, where leaving it is the hole.
// Guessing wrong in the second direction is worse, but guessing at all is what
// produced this finding: a device wired to the wrong thing. So the operator
// says which one this is, with revokeApiTokens.
//
// WHAT IS NOT OPTIONAL IS THE DISCLOSURE. The response always carries what
// survives -- the count and the tokens themselves, name and prefix and scope --
// so no client can render "password changed" without holding the list of
// credentials that still reach this API. The audit event carries the same
// sentence, for the reader who did not do this.
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current string `json:"current"`
		New     string `json:"new"`
		// RevokeAPITokens destroys every API token as part of the change.
		// Absent means false, which is the answer that changes nothing about
		// what this endpoint did before.
		RevokeAPITokens bool `json:"revokeApiTokens"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	user, err := s.store.GetUser()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !user.CheckPassword(req.Current) {
		writeError(w, http.StatusUnauthorized, "current password is incorrect")
		return
	}
	if err := s.store.SetPassword(user.ID, req.New); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// SetPassword bumped the user's token epoch, so every session token issued
	// before this moment — including the one that authenticated this very
	// request — is now refused. That is the point: a password change is what an
	// operator does when they think somebody else is holding their session, and
	// it has to actually end that session.
	//
	// Re-issuing here means the operator changing their own password stays
	// logged in on this device while every other copy of the old token stops
	// working. If the re-issue fails, the response still reports success,
	// because the password genuinely did change; the operator lands back at the
	// login screen on their next request, which is the safe direction to fail.
	token, err := s.sessions.Issue(user.ID, user.Username)
	if err == nil {
		_ = s.sessions.SetSession(w, r, token)
	}
	// AFTER the password is settled, so a failed revoke cannot be mistaken for
	// a failed password change. A revoke that errors is reported in the body
	// rather than as a 500: the password DID change, the client must not retry
	// it, and the tokens are then listed as surviving -- which they are.
	revoked := 0
	revokeErr := ""
	if req.RevokeAPITokens {
		n, err := s.store.DeleteAllAPITokens()
		if err != nil {
			s.log.Error("could not revoke API tokens during a password change", "err", err)
			revokeErr = "the password changed, but the API tokens could not be revoked: " + err.Error()
		}
		revoked = int(n)
	}

	// Read back rather than inferred, so the list is what the database holds
	// and not what the branch above believes it did.
	surviving, err := s.store.ListAPITokens()
	if err != nil {
		s.log.Error("could not list API tokens after a password change", "err", err)
	}

	// Raised after the store call and regardless of whether the re-issue above
	// worked, because the password genuinely did change either way -- and the
	// operator who did NOT do this is the reader who needs it most, at the exact
	// moment their own session stopped working.
	s.publishAudit(auditPasswordChanged(s.clientIP(r), revoked, len(surviving)))

	body := map[string]any{
		"status": "password changed",
		// Always present, both of them, and `apiTokens` is a list rather than
		// a flag: a client that renders this response cannot show success
		// without having been handed the credentials that still work.
		"apiTokensRevoked": revoked,
		"apiTokens":        surviving,
	}
	if len(surviving) > 0 {
		body["apiTokensNote"] = fmt.Sprintf(
			"%s NOT revoked by this change and can still reach the API. "+
				"Revoke them if you are changing this password because a credential leaked.",
			plural(len(surviving), "API token was", "API tokens were"))
	}
	if revokeErr != "" {
		body["apiTokensError"] = revokeErr
	}
	writeJSON(w, http.StatusOK, body)
}

// ------------------------------------------------------------------- system

// storeSettingsForSource is what an endpoint means by "the settings": the
// stored document, with a source's ingest block laid over the singleton one.
// id names the programme the caller means; nil is the default source. It
// returns the source it used, nil on an install with none.
//
// It reproduces engine.effectiveSettings (engine.go, `settings.Ingest =
// src.Ingest`) deliberately, because that overlay is the whole difference
// between the two spellings and getting it wrong is silent. The settings
// blob's own ingest block predates sources and NO engine reads it -- an
// endpoint that reported it would be describing an ingest nothing serves,
// while the operator's encoder connects somewhere else entirely.
//
// The store rather than a running engine, which also fixes a lag: an engine's
// snapshot is whatever its last reconcile installed, so GET /system described
// the previous listener ports until something reconciled.
//
// The returned row is not a convenience: /system renders an ingest URL and an
// SRT passphrase out of that block, and an operator who copies it has no way to
// tell which programme's encoder it configures. Handing the caller the source
// back is what lets the answer say so (#551).
func (s *Server) storeSettingsForSource(id *int64) (db.Settings, *db.Source, error) {
	settings, err := s.store.GetSettings()
	if err != nil {
		return settings, nil, err
	}
	src, err := s.overlaySourceIngest(&settings, id)
	return settings, src, err
}

// defaultSourceID is which source an unscoped endpoint speaks for: the one the
// default engine is RUNNING, and only the store's ordering when no engine is.
//
// The two disagree, in one direction, and the difference is an operator
// pointing an encoder at a dead port. Manager.Default() is the first source
// that BUILT an engine -- Manager.reconcile logs "cannot build engine for
// source" and carries on -- while db.DefaultSourceID() is the first row by
// position whether anything is listening for it or not. Take the row on an
// install whose lowest-positioned source failed to come up and /system
// advertises that source's ingest URL and passphrase, with no listener behind
// either; the engine's snapshot, which this replaced, never could.
//
// The store is the answer when there is no engine at all, which is the whole
// reason this endpoint stopped asking one.
func (s *Server) defaultSourceID() (int64, error) {
	if s.mgr != nil {
		// The nil check is NOT the precondition of the call any more --
		// Engine.SourceID answers 0 on a nil receiver, as of the same commit
		// this note is in -- and deleting it on those grounds would change
		// what this function means. A nil engine returning 0 would be handed
		// straight back as "the default source is id 0" and the store would
		// never be consulted, so an install whose lowest-positioned source
		// failed to build would advertise a source that does not exist
		// instead of falling through to the row that does. The check is what
		// selects between the two answers below, not armour around a deref.
		if e := s.mgr.Default(); e != nil {
			return e.SourceID(), nil
		}
	}
	return s.store.DefaultSourceID()
}

// handleSystem describes the BOX -- version, FFmpeg, GPUs -- plus one thing
// that is not the box's at all: the ingest URL an encoder is pointed at.
//
// THE URL NAMES ITS PROGRAMME (#551). It is built from one source's ingest
// block, passphrase included, and an operator who copied it to configure Studio
// B's encoder was pointing that encoder at Main -- publishing a second feed
// into programme 1, or being rejected by a passphrase, with nothing on the
// response saying which programme the URL was for. `?source=<id>` now selects
// the programme, and the answer carries `ingestSourceId` and
// `ingestSourceName` either way, so the default is a stated choice rather than
// a silent one.
//
// WHY NOT scopedEngine, which would REFUSE rather than label: this route is not
// programme-shaped. Most of what it returns describes the machine, the setup
// wizard reads it before any source exists, and the encoder list and GPU scan
// have nothing to do with a programme -- so a source_required refusal here
// would take down a page that is mostly right in order to scope one field of
// it. Control would mean moving the ingest half onto a route of its own, which
// is a route-table change (ledger, docs and the UI's setup flow) rather than a
// scoping one. Warning is what is affordable here, and the label is the
// warning.
func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	named, ok := s.namedSourceParam(w, r)
	if !ok {
		return
	}
	settings, ingestSource, err := s.storeSettingsForSource(named)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	spec := ffmpeg.IngestSpec{
		Kind:          ffmpeg.IngestKind(settings.Ingest.Mode),
		SRTPort:       settings.Listeners.SRTPort,
		SRTPassphrase: settings.Ingest.SRT.Passphrase,
		SRTLatencyMS:  settings.Ingest.SRT.LatencyMS,
		RTMPPort:      settings.Listeners.RTMPPort,
		RTMPApp:       settings.Ingest.RTMP.App,
		// No RTMPAddress. Only PublicIngestURL is read below, and that renders
		// the server half alone -- the address is per source and belongs on the
		// Sources page, next to the button that rotates it.
		// Verbatim for an operator, masked for a read-scoped token below.
		//
		// An rtsp://user:pass@cam/ source carries a credential in its userinfo,
		// and the operator has to see which source is actually being dialled --
		// that is the entire reason this field exists. What used to stand here
		// was an argument that redacting it would be theatre "because the same
		// caller can read the identical string out of GET /settings". Scopes
		// falsified that premise: both readers are now a read-scoped bearer, so
		// the two disclosures reinforced each other rather than excusing each
		// other. Both are masked now.
		PullURL: settings.Ingest.Pull.URL,
	}
	host := r.Host
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}

	// The one field on this endpoint that is a credential, and it is a
	// CONSTRUCTED one, which is why struct tags could never have covered it:
	// PublicIngestURL renders srt://host:port?...&passphrase=<cleartext> in SRT
	// mode and returns the pull URL verbatim, userinfo and all, in pull mode.
	// redact.RedactURL masks both shapes, and it is the same function
	// supervisor already runs over every FFmpeg argv -- which is exactly why
	// GET /processes was clean through this whole review and this route was
	// not.
	ingestURL := spec.PublicIngestURL(host)
	if readScopeCannotSeePublishTokens(r) {
		ingestURL = maskURL(ingestURL)
	}

	principalVaryingResponse(w)
	// The FFmpeg document and the GPU beside it are one generation of
	// detection, so a re-detect cannot serve a new node with the old verdicts.
	snap := s.tools().Probed(r.Context(), true)
	var ffmpegDoc any = s.tools()
	if s.tools() != nil {
		ffmpegDoc = snap.ToolsJSON()
	}
	out := map[string]any{
		"version": s.version,
		"ffmpeg":  ffmpegDoc,
		// What the machine has, as opposed to what the FFmpeg build lists. It
		// rides on /system because the two are only meaningful together: an
		// encoder list without the hardware behind it is what made the rendition
		// editor offer NVENC on an AMD box in the first place. Cached after the
		// first scan, so this stays a cheap endpoint.
		"gpu":        snap.GPU,
		"ingestUrl":  ingestURL,
		"ingestMode": settings.Ingest.Mode,
		"maxTracks":  routing.MaxTracks,
		"tlsEnabled": s.cfg.ServesTLS(),
		"dataDir":    s.cfg.DataDir,
		"uiBuilt":    UIBuilt(),
	}
	// Which programme ingestUrl and ingestMode are FOR. Absent only on an
	// install with no source at all, where there is no programme to name and
	// the URL describes the listener rather than a feed.
	if ingestSource != nil {
		out["ingestSourceId"] = ingestSource.ID
		out["ingestSourceName"] = ingestSource.Name
	}
	writeJSON(w, http.StatusOK, out)
}

// namedSourceParam reads `?source=<id>` for a route that ACCEPTS a programme
// without requiring one, and returns nil when the request named none.
//
// The spelling is scopedEngine's, deliberately -- one parameter name across
// every programme-scoped route, so a client does not have to remember which of
// two words this one takes. What differs is the answer to silence: scopedEngine
// refuses on a multi-source install because everything it serves belongs to one
// programme, and a route that is mostly about the box cannot refuse for the one
// field of it that is not.
//
// A malformed or unknown id is still a 400. Naming a programme and being served
// a different one is the whole defect; silently ignoring the parameter would be
// that defect with the operator's own request as the evidence they were heard.
func (s *Server) namedSourceParam(w http.ResponseWriter, r *http.Request) (*int64, bool) {
	id, named, ok := s.parseSourceParam(w, r)
	if !ok || !named {
		return nil, ok
	}
	if _, err := s.store.GetSource(id); err != nil {
		writeErrorCode(w, http.StatusBadRequest, codeSourceRequired,
			fmt.Sprintf("there is no source %d on this install.", id)+s.availableSources())
		return nil, false
	}
	return &id, true
}

// ------------------------------------------------------------ version check

// updateFeedURL is the release feed consulted. A var so a test can point it at
// a local server; nothing reads it until an operator asks for a check.
var updateFeedURL = "https://api.github.com/repos/" + releaseRepo + "/releases/latest"

const (
	// updateCheckTTL keeps a bored operator clicking Check from spending the 60
	// requests an hour GitHub allows an unauthenticated client.
	updateCheckTTL = 6 * time.Hour
	// A check is a convenience, so it must never hold a request open long
	// enough for the console to look hung.
	updateCheckTimeout = 5 * time.Second
)

var updateHTTPClient = &http.Client{Timeout: updateCheckTimeout}

// updateCache lives at package scope rather than on Server because there is one
// server per process and this is the only state the feature has. Mutex-guarded
// because two open tabs will race.
var updateCache struct {
	sync.Mutex
	at     time.Time
	latest string
	url    string
	failed bool
}

// versionInfo is what both version endpoints return. Latest, ReleaseURL and
// CheckedAt stay empty until an operator has run a check at least once.
type versionInfo struct {
	Version    string `json:"version"`
	Latest     string `json:"latest,omitempty"`
	ReleaseURL string `json:"releaseUrl,omitempty"`
	// UpdateAvailable is only ever true on a confident comparison of two
	// semantic versions.
	UpdateAvailable bool `json:"updateAvailable"`
	// Comparable is false when either side is not a semantic version — a dev
	// build or a commit hash. The tag that was found is still reported: saying
	// "there is a v1.4.0, work out for yourself whether you have it" beats
	// saying nothing, which is how an operator misses a release entirely.
	Comparable  bool   `json:"comparable"`
	CheckedAt   string `json:"checkedAt,omitempty"`
	CheckFailed bool   `json:"checkFailed,omitempty"`
	// OnAir is what a restart would interrupt, reported alongside the version so
	// the answer to "should I upgrade now" arrives with the answer to "is there
	// an upgrade". Two round trips would let a UI show an enabled button while
	// a broadcast was starting between them.
	OnAir engine.OnAir `json:"onAir"`
	// OnAirSummary is the sentence to show, empty when nothing is at stake. The
	// server owns the wording because the same refusal has to reach a terminal
	// as well as a browser, and two phrasings is how they come to disagree.
	OnAirSummary string `json:"onAirSummary,omitempty"`
}

// handleVersion reports the running build plus whatever a previous check found.
// It never touches the network. A self-hosted server that phones home without
// being asked is a trust violation, so reaching GitHub is a separate endpoint
// the operator has to invoke, nothing schedules it, and startup never waits on
// it.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.versionInfo())
}

// handleCheckUpdate is the opt-in. Invoking it is the consent: no config flag
// to forget, and an install that never calls it never contacts GitHub.
func (s *Server) handleCheckUpdate(w http.ResponseWriter, r *http.Request) {
	updateCache.Lock()
	fresh := !updateCache.at.IsZero() && time.Since(updateCache.at) < updateCheckTTL
	updateCache.Unlock()

	if !fresh {
		// The lock is deliberately not held across the request: a five-second
		// fetch must not block the read endpoint. Two simultaneous clicks
		// costing two requests is cheaper than that.
		latest, url, err := fetchLatestRelease(r.Context())

		updateCache.Lock()
		updateCache.at = time.Now()
		updateCache.failed = err != nil
		if err == nil {
			updateCache.latest, updateCache.url = latest, url
		}
		updateCache.Unlock()

		if err != nil {
			// Quiet on purpose. A server with no outbound internet is a
			// supported deployment, and it must not grow an error banner for
			// declining to reach a service it was never promised. The operator
			// gets checkFailed; the detail is in the log.
			s.log.Debug("update check failed", "err", err)
		}
	}
	writeJSON(w, http.StatusOK, s.versionInfo())
}

func (s *Server) versionInfo() versionInfo {
	info := versionInfo{Version: s.version}
	// Surveyed on EVERY call, including the ones that return before the cache
	// is consulted. What is on air changes minute to minute; the release feed
	// changes weekly, and caching them together would let a stale "nothing is
	// live" outlive the broadcast it described.
	if s.mgr != nil {
		info.OnAir = s.mgr.OnAir()
		info.OnAirSummary = info.OnAir.Summary()
	}

	updateCache.Lock()
	defer updateCache.Unlock()
	if updateCache.at.IsZero() {
		return info
	}
	info.CheckedAt = updateCache.at.UTC().Format(time.RFC3339)
	info.CheckFailed = updateCache.failed
	info.Latest = updateCache.latest
	info.ReleaseURL = updateCache.url
	info.UpdateAvailable, info.Comparable = newerThan(info.Latest, s.version)
	return info
}

func fetchLatestRelease(ctx context.Context) (tag, url string, err error) {
	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, updateFeedURL, nil)
	if err != nil {
		return "", "", err
	}
	// GitHub rejects a request with no User-Agent outright.
	req.Header.Set("User-Agent", "polyemesis")
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := updateHTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("release feed returned %s", resp.Status)
	}

	var release struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	// The real payload is a few kB; the cap stops a hijacked or redirected feed
	// from being buffered wholesale.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(release.TagName) == "" {
		return "", "", errors.New("release feed returned no tag")
	}
	return release.TagName, release.HTMLURL, nil
}

// newerThan reports whether latest is strictly newer than current, and whether
// the two could be compared at all. Both answers are needed: an unparseable
// version must not be reported as up to date, and it must not be reported as
// out of date either.
func newerThan(latest, current string) (newer, canCompare bool) {
	l, ok := parseSemver(latest)
	if !ok {
		return false, false
	}
	c, ok := parseSemver(current)
	if !ok {
		return false, false
	}
	// A BUILD FROM SOURCE IS NOT A PRE-RELEASE OF THE TAG IT NAMES.
	//
	// `git describe --tags` emits `v0.6.0-167-g346af01`, meaning 167 commits
	// AFTER v0.6.0. parseSemver reads everything past the first hyphen as a
	// pre-release, and compareSemver then applies the semver rule that a
	// release outranks any pre-release of the same numbers -- correctly, for a
	// real `-rc1`. The result on a source build is the banner offering v0.6.0
	// as an upgrade over v0.6.0-167-g346af01, which is a DOWNGRADE, and
	// "Prepare update" would stage it.
	//
	// It is worst for the operators who are most current: right now a build
	// from main is the only way to have 0.7.0's security fixes, and those are
	// exactly the installs being told they are behind.
	//
	// NOT-COMPARABLE rather than "newer", because that is the truth. A source
	// build cannot be ordered against a release feed: it may be ahead of the
	// tag it names and behind some later tag, and nothing in the string says
	// which. This function already returns `comparable` for precisely this --
	// "an unparseable version must not be reported as up to date, and it must
	// not be reported as out of date either" -- and a describe build is the
	// same situation wearing a parseable shape.
	if isSourceBuild(c.pre) {
		return false, false
	}
	return compareSemver(l, c) > 0, true
}

// describeSuffix matches the `<commits>-g<sha>` tail `git describe --tags`
// appends, with the optional `-dirty` a working tree adds.
//
// Anchored at both ends so a genuine pre-release cannot match: `rc1` has no
// commit count, `beta-2-gabcdefg` would need the whole string to be the
// suffix, and `0-g1234567` -- zero commits past the tag, which git emits only
// with --long -- is still a source build and still not orderable.
var describeSuffix = regexp.MustCompile(`^[0-9]+-g[0-9a-f]{7,40}(-dirty)?$`)

func isSourceBuild(pre string) bool { return describeSuffix.MatchString(pre) }

type semver struct {
	nums [3]int
	pre  string
}

func parseSemver(s string) (semver, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	// Build metadata never affects precedence.
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}

	var v semver
	if i := strings.IndexByte(s, '-'); i >= 0 {
		v.pre, s = s[i+1:], s[:i]
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return semver{}, false
		}
		v.nums[i] = n
	}
	return v, true
}

func compareSemver(a, b semver) int {
	for i := range a.nums {
		if a.nums[i] != b.nums[i] {
			if a.nums[i] > b.nums[i] {
				return 1
			}
			return -1
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	// A release outranks any pre-release of the same numbers, which is what
	// stops v1.2.0-rc1 from looking newer than the v1.2.0 already installed.
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	}
	// Lexical order between two pre-releases. Not full semver precedence, but
	// the only case it decides is "which release candidate", and being wrong
	// there costs an operator one glance at the changelog.
	return strings.Compare(a.pre, b.pre)
}

// statusPayload is the status of the BOX, and the one place it is assembled.
//
// The destination list must not come from a single engine. s.eng() is
// mgr.Default(), whose Status is scoped to its own programme (#515), so reading
// it here gave a multi-source install the selected programme's destinations and
// nothing for the others -- in the dashboard's grouped list and in the
// WebSocket push, which is the same payload arriving by a different door.
//
// It exists as a function because those two doors drifted apart once already:
// each built the payload itself, so fixing one left the other wrong and the UI
// showed different things depending on whether it had polled or been pushed.
//
// THE ENGINE IS AN ARGUMENT, not a reach (#543). Everything in this payload
// except the destination list -- the ingest state, the relay counters, the
// renditions, the recorder, the failover tier, the track layout -- came off
// s.eng(), so a multi-source install read Studio B's destinations grouped
// under Main's ingest, Main's relay and Main's failover selector. An operator
// reading "primary" was reading a programme they were not looking at. Passing
// the engine in means the caller has had to resolve one, and the two callers
// resolve it the same way: scopedEngine.
func (s *Server) statusPayload(eng *engine.Engine) engine.Status {
	st := eng.Status()
	st.Destinations = s.linkVerticalPairs(s.mgr.DestinationStatuses())
	return st
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.statusPayload(eng))
}

// handleSource is the ingest layout the routing editor draws from, and it is
// the read #527's write is validated against.
//
// Scoped for that reason as much as its own: unscoped, the editor showed
// Main's track list and the create guard checked against Main's tracks, both
// consistently wrong, which is exactly why nothing looked odd.
func (s *Server) handleSource(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, eng.SourceInfo())
}

// handlePutAnnotations records what each incoming audio track is.
//
// Roles describe the feed, so they are stored once on the ingest rather than
// per destination, and every destination recompiles against them. That does
// mean a save can move audio: a role exclusion or a denoise tick changes the
// filter string, and the reconcile below restarts the destinations that
// changed. Destinations whose graph is unaffected are left running.
//
// WHICH programme is therefore not a detail: this route restarts live
// destinations, and it restarted the DEFAULT programme's whatever the operator
// was looking at (#497) -- fired by a 500 ms debounce, with no click and no
// confirmation. scopedEngine refuses rather than guessing on an install that
// runs more than one.
func (s *Server) handlePutAnnotations(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	var req struct {
		Annotations []routing.TrackAnnotation `json:"annotations"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	// Validated before the store is touched, and with routing's own validator,
	// so the message an operator sees here is worded like every other routing
	// error they have already met.
	if err := routing.ValidateAnnotations(req.Annotations); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Onto the SOURCE, not the settings singleton.
	//
	// Annotations describe what the tracks of one particular feed are -- which
	// is the music, which is the mic -- so they are a property of a source, and
	// with several sources they have to be. They used to live in
	// settings.Ingest, and when the engine started reading its ingest from the
	// source row instead they silently stopped arriving: role exclusion stopped
	// dropping the music track and stems went back to being named track1,
	// track2, track3. The audio acceptance suite caught it.
	src, err := s.store.GetSource(eng.SourceID())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	src.Ingest.Annotations = req.Annotations
	if err := s.store.UpdateSource(src); err != nil {
		writeStoreError(w, err)
		return
	}
	// Also mirrored into settings, so a client reading GET /settings still sees
	// the annotations it wrote and an install that later drops back to a single
	// source keeps them.
	//
	// Through UpdateSettings like every other read-modify-write of the document:
	// the mirror rewrites the whole blob, so on its own it would discard a
	// concurrent settings save entirely. A failure is still only warned about --
	// the annotations are already on the source, which is where the engine reads
	// them from, so the save itself succeeded and refusing it now would be a lie.
	//
	// NEW BEHAVIOUR worth naming: this path now validates, because
	// UpdateSettings validates. A stored document that is invalid for some
	// unrelated reason used to get the mirror written anyway by raw PutSettings;
	// now the mirror is skipped and only the log line says so. That is the safer
	// direction -- it is how a document stops being repeatedly re-stored while
	// broken -- but it means GET /settings can report annotations that differ
	// from the source row until the underlying invalidity is fixed. The engine
	// reads the SOURCE, so nothing on air is affected.
	//
	// ONLY FOR THE DEFAULT PROGRAMME, which is the only one the settings
	// singleton can describe. There is one settings document and several
	// sources, so mirroring programme 2's labels into it would overwrite
	// programme 1's for every reader of GET /settings -- the same
	// one-document-many-programmes confusion as #497, arriving through the
	// back door of a compatibility mirror.
	if eng.SourceID() == s.eng().SourceID() {
		if _, err := s.store.UpdateSettings(func(settings *db.Settings) error {
			settings.Ingest.Annotations = req.Annotations
			return nil
		}); err != nil {
			s.log.Warn("annotations saved to the source but not mirrored to settings", "err", err)
		}
	}
	if rw := s.reconcileNow("the annotations"); rw != "" {
		writeError(w, http.StatusInternalServerError, rw)
		return
	}
	writeJSON(w, http.StatusOK, eng.SourceInfo())
}

// handleSwitchSource puts one failover source on air by hand.
//
// Manual is the DEFAULT return mode, so without this route the only thing that
// can ever hand control back after an automatic switch is another automatic
// switch — the operator would watch the slate with no way to leave it. "auto"
// clears the pin and returns the tier to its detector.
//
// Scoped like every other member of the #497 family: a failover switch is one
// programme going to its backup feed, and asking the default engine for it put
// a DIFFERENT programme on its slate while reporting success for the one the
// operator named.
func (s *Server) handleSwitchSource(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	var req struct {
		Source string `json:"source"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := eng.SwitchSource(req.Source); err != nil {
		// Every failure here is the operator asking for something this
		// configuration cannot do — an unknown name, or a tier that is off.
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, eng.Failover())
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		// The host reading comes off the manager, not off this programme: it
		// describes the box, and an install running three sources used to have
		// three samplers of it disagreeing by a tick.
		"system":  s.hostSystem(),
		"bitrate": s.ingestBitrate(),
		"relay":   s.relayStats(),
	})
}

// handleLevels is the meters, and a meter that answers for the wrong programme
// is worse than one that does not answer: silence on Studio B reads as audio,
// and audio on Studio B reads as whatever Main happens to be doing.
func (s *Server) handleLevels(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	levels, at := eng.Levels()
	// feed says whether this reading is current, so a dial can show NO FEED
	// rather than a frozen bar. See levels_feed.go.
	feed := levelsFeedState(at, time.Now(), eng.MeterInterval())
	writeJSON(w, http.StatusOK, map[string]any{"levels": levels, "at": at, "feed": feed})
}

// handleMetrics renders the Prometheus exposition.
//
// The route is authenticated; it is not open from loopback. Loopback is the
// wrong gate for the way this server is actually deployed: Prometheus usually
// runs in a neighbouring container, so its scrape never arrives from
// 127.0.0.1, and with TrustProxyHeaders on, every request arrives from a proxy
// that does. The check would be too strict and too lax at once. An API token
// is neither — it is issued and revoked from the tokens page like any other,
// and Prometheus sends one natively with `authorization` or `bearer_token_file`
// in the scrape config. A session cookie is accepted as well, so an admin who
// is already signed in can just open the URL.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	// EVERY programme's destinations, not the default engine's. A scrape that
	// silently covers one source is worse than one that fails: a missing series
	// is indistinguishable from a destination nobody configured, so an alert
	// that should fire on a dead destination simply never evaluates.
	dests := s.mgr.DestinationStatuses()

	snap := metrics.Snapshot{
		Version:      s.version,
		Uptime:       time.Since(s.startedAt),
		Destinations: make([]metrics.Destination, 0, len(dests)),
		// AND EVERY PROGRAMME'S INGEST AND RELAY, for the same reason and by
		// the same argument (#528). The destination half was swept in #523 and
		// this half was left on s.eng() -- so on a multi-source install the
		// alert the Sources comment tells you to write, `ingest_up == 0 and
		// on() sources > 0`, could not fire for programme 2 at all. The
		// destination series went down, the ingest series that EXPLAINS why did
		// not move, and the operator was left with an effect and no cause.
		//
		// cmd/polyemesis/mqtt.go's snapshot has iterated Engines() per source
		// since it landed. This is the same walk; Prometheus was the one
		// telemetry surface still speaking for programme 1 alone.
		Ingests: s.ingestSnapshots(),
	}

	// A scrape says how many programmes exist, so an alert can tell a server
	// nobody has configured from one whose broadcast ended -- every other
	// series reads zero in both cases.
	//
	// A count that will not read OMITS the series, the same rule the setup
	// status follows. It is the one number here where a fabricated zero is not
	// a smaller version of the truth but its opposite: 0 means "nobody has
	// configured this install", so a sqlite hiccup would silence an outage
	// alert and fire a first-run alert at a live broadcast. Absent is a state
	// Prometheus can already ask about with absent(); a wrong 0 is not.
	if n, err := s.store.CountSources(); err == nil {
		snap.Sources = &n
	} else {
		s.log.Warn("metrics: source count unavailable", "err", err)
	}

	for _, d := range dests {
		snap.Destinations = append(snap.Destinations, metricsDestination(d))
	}

	// A scrape reports what it can. Failing the whole endpoint because the
	// recordings volume is momentarily unreadable would also lose the ingest
	// and destination series, which are the ones an alert is watching.
	if u, err := s.recordings().Usage(); err == nil {
		snap.Recordings = metrics.Recordings{
			Files:      u.Count,
			UsedBytes:  u.UsedBytes,
			FreeBytes:  u.FreeBytes,
			TotalBytes: u.TotalBytes,
		}
	} else {
		s.log.Warn("metrics: recordings usage unavailable", "err", err)
	}

	// The same install-wide sums GET /alerts/meta serves, so the scrape and
	// the automation page cannot disagree. Only with a manager: without one
	// there is no notifier, and zeros would read as "nothing has failed".
	if s.mgr != nil {
		st := s.alertStats()
		snap.Alerts = &metrics.AlertDeliveries{Sent: st.Sent, Failed: st.Failed, LastSent: st.LastSent}
	}

	// The public player's viewers and QoE. Nil without a playout manager, and
	// then the families are omitted rather than published as zeros.
	snap.Playout = s.playoutMetrics()
	snap.Audience = s.audienceMetrics()

	sys := s.hostSystem()
	snap.Host = metrics.Host{
		CPUPercent:     sys.CPUPercent,
		MemUsedBytes:   sys.MemUsedBytes,
		MemTotalBytes:  sys.MemTotalBytes,
		ProcCPUPercent: sys.ProcCPUPercent,
		ProcMemBytes:   sys.ProcMemBytes,
		NumCPU:         sys.NumCPU,
	}

	w.Header().Set("Content-Type", metrics.ContentType) // NOSONAR: header names stay literal, shape_derivation_test scans for them
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, metrics.Render(snap))
}

// metricsDestination is one destination's scrape row. It is separate from
// handleMetrics so a test can hand it a running process's progress: the
// engine's statuses come from supervised FFmpeg children, and a copy that
// forgot a field here (the output counters read zero for exactly that reason
// until row 7) would otherwise pass every test that renders a snapshot built
// by hand.
func metricsDestination(d engine.DestStatus) metrics.Destination {
	md := metrics.Destination{
		// A destination that is not running has no supervised process at
		// all; reporting it as stopped keeps its state series meaningful
		// instead of leaving every state at zero.
		Process:  metrics.Process{State: string(supervisor.StateStopped)},
		ID:       d.ID,
		Name:     d.Name,
		Kind:     string(d.Kind),
		Platform: string(d.Platform),
		Enabled:  d.Enabled,
		SourceID: d.SourceID,
		Delay:    metrics.DestDelay{Seconds: d.DelaySeconds, EffectiveSeconds: float64(d.DelaySeconds)},
	}
	if dl := d.Delay; dl != nil {
		md.Delay.EffectiveSeconds = dl.EffectiveSeconds
		md.Delay.Fill = dl.Fill
		md.Delay.MemBytes, md.Delay.DiskBytes = dl.MemBytes, dl.DiskBytes
		md.Delay.DroppedBytes = dl.DroppedBytes
		md.Delay.Draining = dl.Phase == engine.DelayDraining
	}
	// The cause CODE and the hold flag only. d.Reason.Line is FFmpeg's stderr,
	// scrubbed for the status payload but not something to copy into a label:
	// see metrics.Destination.Cause.
	if d.Reason != nil {
		md.Cause = d.Reason.Cause
		md.Held = d.Reason.Held
	}
	if d.Process != nil {
		md.Failures = d.Process.Failures
		md.Process = metrics.Process{
			State:       string(d.Process.State),
			Restarts:    d.Process.Restarts,
			BitrateKbps: d.Process.Progress.BitrateKbps,
			DropFrames:  d.Process.Progress.DropFrames,
			// The destination's verdict, NOT d.Process.Stalled: the process
			// flag is also set on every destination while the ingest is lost,
			// and _up would then page once per destination for one lost
			// source. See engine.DestStatus.Stalled.
			Stalled: d.Stalled,
		}
		md.OutTimeMS = d.Process.Progress.OutTimeMS
		md.OutputBytes = d.Process.Progress.TotalSize
	}
	return md
}

// ingestSnapshots is one ingest-and-relay reading per running programme.
//
// Walked off the manager rather than read off the default engine, which is the
// whole of #528: the ingest is the upstream cause of every destination going
// down, and it was the one telemetry surface that still described programme 1
// only.
//
// The bitrate comes from the RELAY's own monitor, not the ingest child's
// -progress line, for the reason ingestBitrate gives: it is the series the
// dashboard graphs, so the metric cannot disagree with what an operator is
// looking at while they read it. Per engine here, where ingestBitrate is the
// default engine's and stays that way -- it feeds one unscoped graph.
func (s *Server) ingestSnapshots() []metrics.Ingest {
	if s.mgr == nil {
		return nil
	}
	engines := s.mgr.Engines()
	out := make([]metrics.Ingest, 0, len(engines))
	srtLinks, groups := s.mgr.SRTLinks(), s.mgr.SRTLAGroups()
	for _, e := range engines {
		out = append(out, s.engineIngest(e, srtLinks, groups))
	}

	// AND EVERY PROGRAMME WITH NO ENGINE, as stopped. Sync logs and carries on
	// when one source's engine fails to build or start, so the walk above
	// could leave a configured programme with no series at all -- and a
	// series that does not exist cannot fire `ingest_up == 0`, nor the
	// `ingest_bitrate == 0 and on() sources > 0` alert MONITORING.md
	// recommends. The same sweep DestinationStatuses does for that
	// programme's destinations (#540), for its ingest.
	rows, err := s.store.ListSources()
	if err != nil {
		// The engines' answer is still worth returning; see
		// DestinationStatuses for the same choice.
		s.log.Warn("metrics: cannot list sources to check for programmes with no engine", "err", err)
		return out
	}
	seen := make(map[int64]bool, len(out))
	for _, in := range out {
		seen[in.ID] = true
	}
	for _, src := range rows {
		if seen[src.ID] {
			continue
		}
		out = append(out, metrics.Ingest{
			Process:  metrics.Process{State: string(supervisor.StateStopped)},
			ID:       src.ID,
			Name:     src.Name,
			NoEngine: true,
		})
	}
	return out
}

// engineIngest builds the ingest row for one engine that is running.
func (s *Server) engineIngest(e *engine.Engine, srtLinks []srtserver.LinkStats, groups []srtla.GroupStats) metrics.Ingest {
	st := e.Status()
	in := metrics.Ingest{
		// A programme with no ingest child is REPORTED AS STOPPED rather
		// than omitted, the same rule the destination series follow: an
		// absent series and a stopped one are indistinguishable to an
		// alert, and only one of them is true.
		Process: metrics.Process{State: string(supervisor.StateStopped)},
		ID:      e.SourceID(),
		Name:    e.SourceName(),
		Relay: metrics.Relay{
			Subscribers: len(st.Relay.Subscribers),
			RxPackets:   st.Relay.RxPackets,
			RxBytes:     st.Relay.RxBytes,
			TxPackets:   st.Relay.TxPackets,
			Dropped:     st.Relay.Dropped,
		},
	}
	in.State = string(s.mgr.IngestState(e, st.Ingest))
	if st.Ingest != nil {
		in.Restarts = st.Ingest.Restarts
	}
	if b := e.Monitor().Bitrate(); len(b) > 0 {
		in.BitrateKbps = b[len(b)-1].Kbps
	}
	if g := bondedFor(linkForCard(srtLinks, e.SourceID()), groups); g != nil {
		in.BondedLinks = len(g.Links)
	}
	if fo := st.Failover; fo != nil {
		in.Failover = &metrics.Failover{Active: string(fo.Active), Degraded: fo.Degraded != ""}
		if l := fo.PrimaryLink; l != nil {
			in.Failover.RTTMs, in.Failover.LossPercent = l.RTTMs, l.LossPercent
		}
	}
	return in
}

// ----------------------------------------------------------------- settings

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.GetSettings()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// The ingest the server is USING, not the blob's copy of it. Before the
	// redaction below, so a read-scoped token is blanked on the served block.
	if _, err := s.overlaySourceIngest(&settings, nil); err != nil {
		writeStoreError(w, err)
		return
	}
	// HasPassword is derived, never stored in the settings blob.
	//
	// The blob is served straight to the settings page, so a password in it
	// would be handed to every browser that opened Settings. The page gets a
	// boolean instead: enough to render "a password is set" and to offer to
	// clear it, and nothing more.
	if has, err := s.store.HasMQTTPassword(); err == nil {
		settings.MQTT.HasPassword = has
	} else {
		s.log.Warn("cannot tell whether an MQTT password is stored", "err", err)
	}
	// Same for the automod model key, and for the same reason: the page needs
	// to know one is set without ever being handed it.
	if has, err := s.store.HasAutomodKey(); err == nil {
		settings.Automod.Model.HasAPIKey = has
	} else {
		s.log.Warn("cannot tell whether an automod model key is stored", "err", err)
	}
	if has, err := s.store.HasAutomodKeyFor(db.AutomodSlotSecondary); err == nil {
		settings.Automod.Secondary.HasAPIKey = has
	} else {
		s.log.Warn("cannot tell whether a secondary automod model key is stored", "err", err)
	}
	// Whether each checker's CURRENT connection has passed Test -- derived
	// from the pass table, never stored, for the reason newlyEnabledUntested
	// gives. The console unlocks a checker's switch on it.
	settings.Automod.Model.Tested = s.checkerTested(automod.SlotPrimary, settings.Automod.Model)
	settings.Automod.Secondary.Tested = s.checkerTested(automod.SlotSecondary, settings.Automod.Secondary)
	// And whether the protection pack is still waiting on an answer: derived,
	// never stored, so there is no second copy of "undecided" to drift.
	settings.Automod.Protection.Offer = settings.Automod.Protection.State == ""
	// The ingest credentials are sealed the same way the MQTT password and the
	// automod key already were, except that they cannot be moved out of the
	// blob -- the settings page reads and writes them -- so they are blanked on
	// the way out for a read-scoped token instead. See internal/api/redact.go.
	//
	// The version is taken of the UNREDACTED document and then withheld from
	// a read-scoped token: it is a digest of a document that holds ingest
	// credentials, and a client that cannot save has no use for it.
	version := settingsVersion(settings)
	if readScopeCannotSeePublishTokens(r) {
		settings = readSafeSettings(settings)
		version = ""
	}
	principalVaryingResponse(w)
	writeJSON(w, http.StatusOK, versionedSettings{Settings: settings, Version: version})
}

// versionedSettings is what GET /settings serves: the document, plus the
// version a save must send back to be checked against it.
//
// EMBEDDED, for the reason settingsResponse is: the fields stay at the top
// level, and every page that round-trips the document carries `version` back
// on its next PUT without knowing it exists. That is the point -- a check the
// client has to remember to opt into is one the next page forgets.
type versionedSettings struct {
	db.Settings
	Version string `json:"version,omitempty"`
}

// settingsVersion is a digest of the settings document as GET /settings serves
// it -- after the ingest overlay, before the derived "is a secret set" flags,
// which are not part of the blob and change through their own routes.
//
// A DIGEST rather than a stored counter, so no writer can forget to bump it:
// the scheduler's playlist flip, PUT /jobs/policy and PUT /settings all write
// the same blob by different doors, and each of them changes this by changing
// the bytes. Truncated because it identifies a document, and 96 bits is far
// beyond any chance of two versions of one install colliding.
func settingsVersion(st db.Settings) string {
	st.MQTT.HasPassword = false
	st.Automod.Model.HasAPIKey = false
	st.Automod.Secondary.HasAPIKey = false
	st.Automod.Model.Tested = false
	st.Automod.Secondary.Tested = false
	st.Automod.Protection.Offer = false
	// Server bookkeeping, not the operator's document: a Twitch sync that
	// records term ids must not make every open settings page stale.
	st.Automod.Protection.Native = db.ProtectionNative{}
	b, err := json.Marshal(st)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

// takeSettingsVersion removes `version` from a PUT body and returns it.
//
// Removed, not merely read, because the body is then decoded into db.Settings
// with unknown fields refused, and version is not a setting.
func takeSettingsVersion(body []byte) ([]byte, string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		// Not an object: leave it for decodeJSONInto to refuse in its own words.
		return body, "", nil
	}
	raw, ok := fields["version"]
	if !ok {
		return body, "", nil
	}
	delete(fields, "version")
	var version string
	if string(raw) != "null" {
		if err := json.Unmarshal(raw, &version); err != nil {
			return nil, "", badRequestError{"version must be the string GET /settings returned"}
		}
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, "", err
	}
	return out, version, nil
}

// settingsConflictMsg is the sentence a stale save is refused with. It says
// that NOTHING was saved, because the operator's next question is whether half
// of their change landed.
const settingsConflictMsg = "these settings were changed by someone else after this page loaded them, " +
	"so nothing was saved. Reload to see the current settings, then make your change again"

// errSettingsConflict is returned from inside the UpdateSettings closure so the
// refusal happens under the store's lock, against the document about to be
// replaced -- checking before taking the lock would leave a window for exactly
// the interleaving this exists to stop.
var errSettingsConflict = errors.New("settings conflict")

// overlaySourceIngest makes settings.ingest a VIEW of a source's ingest (the
// default one when id is nil) rather than a second copy of it. Only "no such
// source" leaves the blob in place; any other store error is returned, so every
// caller fails the same way instead of describing a stale block.
//
// The engine reads its ingest from the source row, and the Sources page writes
// that row directly without touching the settings blob. So the blob's ingest
// block drifts: the source runs rtmp while the blob still says what it said
// before -- on most installs the unset mode. Serving the blob showed the
// settings page an ingest the server was not using, and because the page PUTs
// the whole document on every save, the write-through in handlePutSettings saw
// "blob != source" and copied the stale block over the live one. Saving a
// recording retention unset the ingest mode; publishes were refused while
// /health said ok.
//
// Reading the source at both ends -- what GET serves and what PUT merges over
// -- makes an unchanged round-trip an identity by construction, instead of
// relying on two stores staying in step. The blob copy is rewritten from the
// source on the next save, which is harmless: nothing reads it while a source
// exists.
//
// With no source there is nothing to view, and the blob stays authoritative;
// that is the install handlePutSettings refuses ingest changes on anyway.
func (s *Server) overlaySourceIngest(settings *db.Settings, id *int64) (*db.Source, error) {
	if id == nil {
		def, err := s.defaultSourceID()
		if errors.Is(err, db.ErrSourceNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		id = &def
	}
	src, err := s.store.GetSource(*id)
	if errors.Is(err, db.ErrSourceNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	settings.Ingest = src.Ingest
	return src, nil
}

// handlePutMQTTPassword sets or clears the broker password.
//
// Its own endpoint rather than a field on the settings blob, for the reason
// above: the blob travels outward on every settings read, and a write-only
// field in a read-write payload is a trap -- a client that PUT back what it
// GOT would blank the password every time.
//
// An empty password CLEARS the stored one. That is the only way to move to an
// anonymous broker without leaving a stale credential behind to be sent to it.
func (s *Server) handlePutMQTTPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.store.PutMQTTPassword(s.box, req.Password); err != nil {
		writeStoreError(w, err)
		return
	}
	// No reconcile call: the MQTT runner polls the settings and notices the
	// password changed by its hash, which is also what makes a rotation to a
	// different password of the same length take effect.
	//
	// Raised here rather than left to PUT /settings, which this endpoint does
	// not go through: the password is sealed straight into the store, so
	// changedSections can never see it. Without this line the channel would
	// report a cosmetic settings tweak and stay silent about a credential
	// rotation, which is exactly backwards. Only the section name travels.
	s.publishAudit(auditSettingsChanged([]string{"mqtt"}, s.clientIP(r)))
	writeJSON(w, http.StatusOK, map[string]bool{"hasPassword": req.Password != ""})
}

// reservedTCPPorts is every TCP port this process already binds for something
// that is not ingest, in a form db.Settings can be validated against.
//
// One entry today: the HTTP listener the web UI and the API answer on. It is a
// LIST rather than a single port so adding the next one -- an ACME challenge
// listener, a metrics port -- is one line here and no change to the rule that
// consumes it.
//
// A zero from ListenPortNumber is dropped rather than passed on. Zero means the
// configured addr named no readable port, not port zero, and reserving it would
// refuse every save on an install whose addr this code merely failed to parse.
func (s *Server) reservedTCPPorts() []db.ReservedTCPPort {
	port := s.cfg.ListenPortNumber()
	if port == 0 {
		return nil
	}
	return []db.ReservedTCPPort{{
		Port: port,
		Why:  "this server already serves the web UI and API on it",
	}}
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	// Buffered before EITHER lock, and the order of these two statements is
	// the whole point. The decode has to happen inside the store's settings
	// mutex -- decoding over the stored document is what makes a partial
	// payload safe -- so reading the network there would hold that lock at the
	// speed of the client's connection, and the server sets no body timeout
	// (ReadHeaderTimeout bounds headers only). The same argument applies to
	// settingsMu below, whose whole job is to make a media delete wait: a save
	// from a stalled connection must not hold it either. See readJSONBody.
	body, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	// The version the client read, if it sent one. See versionedSettings.
	body, sentVersion, err := takeSettingsVersion(body)
	if err != nil {
		writeBadRequestOrStoreError(w, err)
		return
	}

	// settingsMu -- see its declaration on Server. Held for the whole
	// handler rather than trimmed to just the store call: the only cost of
	// the wider scope is a concurrent DELETE /api/v1/media/{name} waiting a
	// little longer, and that is simpler to keep correct than re-deriving
	// the exact validate-and-store boundary by hand at every future edit to
	// this function.
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	// Everything from reading the stored document to storing the new one is one
	// span inside db.UpdateSettings, which holds the STORE's settings lock
	// across it. s.settingsMu above is a different boundary and cannot serve
	// this one: the engine's scheduled playlist flip writes settings too and has
	// no way to reach a mutex that lives on the API server, so a save that read,
	// merged and wrote around it would silently discard whatever the scheduler
	// had just changed -- and, because the settings are one JSON blob, every
	// other field with it.
	//
	// The closure decodes the request over the stored document, so a partial
	// payload still cannot blank fields the client did not send.
	// The stored document as bytes, taken inside the closure below and read
	// after it returns. Bytes rather than a db.Settings copy for the same
	// reason the playlist is copied there: decoding into settings can rewrite
	// slices in place, so a struct copy would not be a snapshot of anything.
	// Marshalling is the cheapest thing that genuinely freezes the value.
	//
	// It never leaves this handler. changedSections compares it and returns
	// section NAMES; nothing derived from these bytes reaches an alert.
	var storedJSON []byte
	// Whether the save asked to change the ingest on an install that has no
	// source to change. Written inside the closure and read after it, which is
	// the only place both the submitted document and the stored one exist at
	// once.
	ingestRefused := false
	settings, err := s.store.UpdateSettings(func(settings *db.Settings) error {
		refused, err := s.mergeSavedSettings(settings, body, sentVersion, &storedJSON)
		if refused {
			ingestRefused = true
		}
		return err
	})
	if writeSettingsSaveError(w, err) {
		return
	}
	// Raised here rather than at the end of the handler: the document is stored
	// by this point, so every remaining exit -- a source update that fails, a
	// reconcile that fails -- is one where the configuration really did change
	// and the operator asking "was that me?" still deserves an answer.
	//
	// Only when something actually moved. Opening the settings page and pressing
	// Save without touching anything is the most common way to reach this
	// handler, and an alert for it is the noise that gets the channel muted.
	//
	// Both marshal errors are swallowed on purpose. changedSections reads
	// unparseable input as "cannot tell" and answers with no alert, which is the
	// right direction: the alternative is guessing that everything changed and
	// sending the noisiest possible message on the least informed possible
	// basis. UpdateSettings has just serialised this same document into SQLite,
	// so neither call can realistically fail anyway.
	savedJSON, _ := json.Marshal(settings)
	// The activity hub caches its filter for a couple of seconds; a save should
	// be felt on the next event, not the one after.
	s.activity.InvalidateSettings()
	// failStored is the only way to answer an error from here down, because
	// every exit from here down happens AFTER the document was stored.
	//
	// It carries the version of what is now stored. Without it the page keeps
	// the version it read, and its next save is refused with settings_conflict
	// -- "changed by someone else" -- about the change the operator just made:
	// a first-time operator who touched the ingest and a recording setting on
	// the default tab got a 503 for the ingest and then a 409 for the retry.
	//
	// `version` is what the conflict check will compare the next save against,
	// so it has to be the digest GET /settings would serve NOW. Each caller
	// passes the document that is true at its exit; "" when the handler cannot
	// know, which leaves the page on its old version -- a false conflict, never
	// a missed one.
	failStored := func(status int, code, msg, version string) {
		writeJSON(w, status, storedSettingsError{
			apiError: apiError{Error: msg, Code: code},
			Version:  version,
		})
	}
	if sections := changedSections(storedJSON, savedJSON); len(sections) > 0 {
		s.publishAudit(auditSettingsChanged(sections, s.clientIP(r)))
	}
	// Ask for the derivative every playlist item needs. AFTER the save, so a
	// rejected settings document never queues a transcode, and before the
	// reconcile below only because a job that is instantly runnable may as well
	// already be queued when the engine looks. See enqueuePlaylistNormalisation
	// for why this is not done from inside the engine.
	s.enqueuePlaylistNormalisation(settings.Failover.Playlist)
	// The ingest block ALSO has to reach the default source, or saving it does
	// nothing at all.
	//
	// Before sources existed, settings.ingest WAS the ingest. Afterwards the
	// engine reads its ingest from the source row -- effectiveSettings does
	// `settings.Ingest = src.Ingest` -- so this endpoint kept accepting an
	// ingest block, storing it, returning 200, and having no effect whatever.
	// The entire ingest editor on the settings page was dead, and an operator
	// changing an SRT port there got a success toast and an unchanged server.
	//
	// Writing it through to the default source restores the old meaning:
	// settings.ingest edits the programme an unscoped request acts on, which is
	// exactly what it edited when there was only one.
	//
	// The three answers DefaultSourceID can give are now three branches, where
	// this used to be one `err == nil` that treated all of them as "skip".
	//
	//   a source        write the block through, as before.
	//   no source       nothing to write it through to. Silent HERE, because
	//                   reaching this line at all means the ingest was
	//                   unchanged -- a change was already refused in the
	//                   closure -- so there is genuinely nothing to do and
	//                   nothing to say. Every other setting in the document has
	//                   just been saved and must not be undone by a 404 about a
	//                   source the operator never asked about.
	//   anything else   a store that cannot be read. Reported: swallowing it
	//                   answered 200 for a save that silently never reached the
	//                   pipeline, which is the failure this whole block exists
	//                   to have stopped happening.
	if !s.writeIngestThrough(w, settings, failStored) {
		return
	}
	// The MANAGER, not the default engine.
	//
	// Settings are install-wide, and some of them are owned by the manager
	// rather than by any one engine -- the one-port SRT listener above all,
	// which is a single listener serving every source. Reconciling only the
	// default engine saved the setting and changed nothing: enabling shared
	// ingest returned 200 while no listener ever bound, which is exactly the
	// kind of silent no-op that is worse than an error.
	if rw := s.reconcileNow("the settings"); rw != "" {
		failStored(http.StatusInternalServerError, "", rw, settingsVersion(settings))
		return
	}
	// Everything the document configures in a running process goes through the
	// one function boot uses too, so the two cannot drift apart.
	s.ApplySettings(settings)
	// The sampler re-times its wait from the new interval at once. Only a save
	// does this: at boot nothing is running to tell.
	if s.audience != nil {
		s.audience.Wake()
	}

	// The refusal, LAST, after everything the same document asked for has
	// actually been applied.
	//
	// Refusing earlier would have been tidier to read and wrong: the rest of
	// the document is already stored by then, so returning above would leave a
	// chat retention window in the database that the Hub is not sweeping on and
	// an automod matrix that is not deciding on -- the silent no-op this
	// handler warns about three times, reintroduced by the guard against a
	// fourth one.
	//
	// codeNoSource, and the same sentence as every other refusal: this is the
	// fresh-install empty state, not a fault, and the dashboard branches on the
	// code rather than reading the English.
	if ingestRefused {
		// The refused ingest was put back to the stored one inside the
		// closure, and with no source there is nothing to overlay, so
		// `settings` is exactly the document GET now serves.
		writeNoSourceStored(w, settingsVersion(settings))
		return
	}

	// The EFFECT, not just the intent. "Saved" is a statement about the
	// database; an operator whose destination card just went grey needs to know
	// their edit did that, and one whose card did NOT move needs to know the
	// edit landed somewhere rather than being stored and ignored.
	//
	// The settings stay at the TOP LEVEL rather than nested under a key. The UI
	// types this response as Settings and assigns it straight into state
	// (`setSettings(await api.putSettings(next))` in three pages), so nesting
	// would silently blank every form on the page. Embedding inlines the
	// settings fields and puts reload alongside them, which is additive.
	//
	// With the version of what was just stored, so the page can save again
	// without reloading. Taken from `settings`, whose ingest block is by now
	// the default source's too (the write-through above), so it is the digest
	// the next GET will serve.
	writeJSON(w, http.StatusOK, settingsResponse{
		Settings: settings,
		Version:  settingsVersion(settings),
		Reload:   s.mgr.LastReload(),
	})
}

// mergeSavedSettings decodes a PUT /settings body over the stored document
// (settings) and refuses what may not be saved; the UpdateSettings closure of
// handlePutSettings. storedJSON receives the stored document as it was, and
// refused reports an ingest change put back for want of a source.
func (s *Server) mergeSavedSettings(settings *db.Settings, body []byte, sentVersion string,
	storedJSON *[]byte) (refused bool, err error) {
	// The merge base for ingest is the SOURCE, not the blob -- before
	// anything below snapshots "what was stored". See
	// overlaySourceIngest: with the blob as the base, a client that
	// PUT back exactly what it GOT wrote the blob's stale ingest over the
	// live source.
	if _, err := s.overlaySourceIngest(settings, nil); err != nil {
		return false, err
	}
	// A SAVE FROM A STALE READ IS REFUSED, not merged.
	//
	// The page PUTs the whole document, so without this the last writer
	// won on every field: a tab opened with an auto-ban armed, another
	// operator disarmed it, the first tab saved a recording retention --
	// and the ban was armed again under a success toast. Refused rather
	// than merged field by field, because only the client knows which
	// fields it meant to change; a merge would have to guess, and the
	// guess that re-arms a ban is the one this is for.
	//
	// Only when a version was SENT. Scripts and older clients that send
	// none keep last-writer-wins, which is what they were written against.
	if sentVersion != "" && sentVersion != settingsVersion(*settings) {
		return false, errSettingsConflict
	}
	stored := snapshotStoredSettings(settings)
	*storedJSON = stored.json
	// Copied BEFORE the decode: it merges into the stored map in place.
	native := cloneNative(settings.Automod.Protection.Native)
	if err := decodeJSONInto(body, settings); err != nil {
		return false, err
	}
	// The platform-term record is the server's, never the client's.
	settings.Automod.Protection.Native = native
	// Stop-on-ingest-loss is the programme's, merged over the SOURCE (the base
	// above), and this write goes through to the default source: turning it ON
	// carries the acknowledgement here too, exactly as a source PUT must.
	if autoStopNewlyEnabledWithoutAck(stored.ingest.AutoStop, settings.Ingest.AutoStop, sentAutoStopAck(body)) {
		return false, badRequestError{db.AutoStopAckText}
	}
	// A per-install MQTT instance when MQTT is first set up with the shared
	// default, so two installs on one broker cannot collide. Never for an
	// install that was ever configured: its topic tree is a contract.
	settings.MQTT.AssignInstanceOnFirstSetup(stored.mqttNeverConfigured, s.mqttInstanceForThisInstall())
	if err := s.checkSavedSettings(settings, body); err != nil {
		return false, err
	}
	if err := s.checkAutomodChange(settings, stored); err != nil {
		return false, err
	}
	// Derived on the way out, never stored: whatever a client sent for
	// these is not a fact about this server.
	settings.Automod.Model.Tested = false
	settings.Automod.Secondary.Tested = false
	settings.Automod.Protection.Offer = false
	if err := s.checkSettingsAgainstStored(settings, stored); err != nil {
		return false, err
	}
	return s.keepIngestWithoutSource(settings, stored.ingest)
}

// writeSettingsSaveError answers a settings save that failed, reporting
// whether it did: a stale version is 409, a refused document 400, and
// anything else the store's answer.
func writeSettingsSaveError(w http.ResponseWriter, err error) bool {
	var invalid db.InvalidSettingsError
	var badRequest badRequestError
	switch {
	case errors.Is(err, errSettingsConflict):
		writeErrorCode(w, http.StatusConflict, codeSettingsConflict, settingsConflictMsg)
	case errors.As(err, &badRequest):
		writeError(w, http.StatusBadRequest, badRequest.Error())
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, invalid.Error())
	case err != nil:
		writeStoreError(w, err)
	default:
		return false
	}
	return true
}

// writeBadRequestOrStoreError answers err as a 400 when it is a
// badRequestError, and as the store's answer otherwise.
func writeBadRequestOrStoreError(w http.ResponseWriter, err error) {
	var badRequest badRequestError
	if errors.As(err, &badRequest) {
		writeError(w, http.StatusBadRequest, badRequest.Error())
	} else {
		writeStoreError(w, err)
	}
}

// writeIngestThrough writes the saved ingest block through to the default
// source, reporting false when it answered the request with a failure.
func (s *Server) writeIngestThrough(w http.ResponseWriter, settings db.Settings,
	failStored func(status int, code, msg, version string)) bool {
	switch id, err := s.defaultSourceID(); {
	case err == nil:
		if src, err := s.store.GetSource(id); err == nil && !ingestEqual(src.Ingest, settings.Ingest) {
			// What GET will serve if the write-through fails: the blob as
			// stored, with the source's ingest -- which is still the old one --
			// overlaid on it.
			served := settings
			served.Ingest = src.Ingest
			src.Ingest = settings.Ingest
			if err := s.store.UpdateSource(src); err != nil {
				failStored(http.StatusBadRequest, "", "ingest settings: "+err.Error(), settingsVersion(served))
				return false
			}
		}
	case errors.Is(err, db.ErrSourceNotFound):
	default:
		// No version here, deliberately: the store cannot say which source GET
		// would overlay, so the page is left on its old one (see failStored).
		writeStoreError(w, err)
		return false
	}
	return true
}

// storedSettings is the stored settings document as it was before a save
// decoded over it: copies, because the decode rewrites slices and maps in
// place.
type storedSettings struct {
	json                   []byte
	playlist               db.PlaylistSettings
	pullURL, backupPullURL string
	ingest                 db.IngestSettings
	rules                  []db.AutomodRule
	on                     map[string]bool
	automod                db.AutomodSettings
	mqttNeverConfigured    bool
}

// snapshotStoredSettings copies what handlePutSettings compares the saved
// document against, before the decode overwrites it.
func snapshotStoredSettings(settings *db.Settings) storedSettings {
	var out storedSettings
	out.json, _ = json.Marshal(settings)
	// The stored playlist, copied BEFORE the decode overwrites it.
	//
	// The copy is not defensive tidiness: json.Unmarshal reuses a slice's
	// backing array when the capacity allows, so decoding into settings can
	// rewrite the stored items IN PLACE and leave "what was already saved"
	// and "what was just sent" as the same memory. playlistUploadProblems
	// needs them to be two different values or it cannot tell an item the
	// operator is introducing from one they inherited.
	out.playlist = db.PlaylistSettings{
		Enabled: settings.Failover.Playlist.Enabled,
		Items:   append([]db.PlaylistItem(nil), settings.Failover.Playlist.Items...),
	}
	// The two stored pull URLs, for the same reason and taken at the same
	// moment. Plain strings need no copy -- a string value IS a snapshot,
	// where the playlist above is a slice whose backing array the decode
	// can rewrite in place. See pullSourceUploadProblems.
	out.pullURL = settings.Ingest.Pull.URL
	out.backupPullURL = settings.Failover.Backup.Pull.URL
	// The whole stored ingest block, copied the same way and for the same
	// reason -- Annotations is a slice the decode can rewrite in place. It
	// is what the write-through below compares against, and what it puts
	// back when there is nothing to write it through TO.
	out.ingest = settings.Ingest
	out.ingest.Annotations = append(
		[]routing.TrackAnnotation(nil), settings.Ingest.Annotations...)
	// The stored automod rules, copied for the same reason as the ingest
	// block above: the decode rewrites the slice in place, so a comparison
	// made afterwards would be a slice against itself.
	out.rules = append([]db.AutomodRule(nil), settings.Automod.Rules...)
	// And the stored armed cells, which newlyArmedOnUnconfigured compares
	// against. A map is shared memory too, so a clone.
	out.on = maps.Clone(settings.Automod.On)
	// And the stored model-checker blocks, which newlyEnabledUntested
	// compares against. Copies: only their connection fields are read.
	out.automod = db.AutomodSettings{Model: settings.Automod.Model, Secondary: settings.Automod.Secondary, Protection: settings.Automod.Protection}
	// Whether MQTT has ever been set up here, for AssignInstanceOnFirstSetup
	// below: off, with no broker URL stored.
	out.mqttNeverConfigured = !settings.MQTT.Enabled && strings.TrimSpace(settings.MQTT.BrokerURL) == ""
	return out
}

// checkSavedSettings is the shape check of a decoded settings document: the
// automod fields sent, Validate, and the TCP ports this process holds.
func (s *Server) checkSavedSettings(settings *db.Settings, body []byte) error {
	// The one section decodeJSONInto's strictness cannot reach: automod
	// has its own UnmarshalJSON. See db.CheckAutomodFields.
	if err := checkSentAutomodFields(body); err != nil {
		return err
	}
	// Validated HERE as well as inside UpdateSettings, and the order is the
	// point: the filesystem check below must never run on a document the
	// shape rules have already refused. Returning the typed error rather
	// than writing the response keeps one 400 mapping below for both
	// validation failures, whichever of the two found it.
	if err := settings.Validate(); err != nil {
		return db.InvalidSettingsError{Err: err}
	}
	// AND THE INGEST LISTENER MAY NOT ASK FOR A PORT THIS PROCESS ALREADY
	// HOLDS.
	//
	// Saving rtmpPort as the server's own HTTP port returned 200. The
	// listener then could not bind on the next reconcile, which logged one
	// ERROR and returned -- and its comment concedes that the log is the
	// only way anybody finds out. Ingest was dead, the settings page showed
	// the port saved and green, and the operator spent the outage debugging
	// their encoder.
	//
	// Here rather than in Settings.Validate for the same reason the rule
	// compile below is here: db does not import config and must not, so a
	// db type structurally cannot see the HTTP port. This handler is the
	// only place both are visible, and it is the only settings writer a
	// person can reach. See db.Settings.TCPPortConflicts for why SRT is not
	// checked -- it is UDP, and sharing a number with HTTP is legal.
	if probs := settings.TCPPortConflicts(s.reservedTCPPorts()); len(probs) > 0 {
		return db.InvalidSettingsError{
			Err: fmt.Errorf("invalid settings: %v", probs),
		}
	}
	return nil
}

// checkAutomodChange refuses an automod change that cannot run: rules that do
// not compile, cells armed over a missing checker, and model checkers
// switched on untested.
func (s *Server) checkAutomodChange(settings *db.Settings, stored storedSettings) error {
	// AND THE AUTOMOD RULES HAVE TO COMPILE -- THE ONES BEING CHANGED.
	//
	// Rule.Compile refuses a bad regex, an empty pattern, an unknown action
	// and a zero-duration timeout -- and nothing called it from here, so a
	// pattern like "(unclosed[" saved with a 200. At apply time NewRuleSet
	// is all-or-nothing, so ApplyAutomod sets rules = nil and EVERY pattern
	// rule stops running, not only the broken one. The narrowest possible
	// typo disarmed the whole checker.
	//
	// Silently, and against three screens saying otherwise: GET /settings
	// listed the rules enabled, GET /automod/matrix reported the checker
	// available, and the UI drew them. The only signal was one log.Error on
	// a server nobody was tailing. An operator who typo'd a pattern last
	// week has had no moderation since and every screen has told them they
	// do.
	//
	// Scoped to a CHANGE, and that is not softness. An install upgrading
	// from a version that accepted a bad pattern already has one stored;
	// refusing every save would leave that operator unable to change
	// anything at all -- their listener port, their recording retention --
	// until they fixed a rule the UI may not even show them. The same trap
	// the alert-rule SSRF guard avoids by refusing at the dial rather than
	// at load. Touch the rules and they must compile; leave them alone and
	// the existing breakage is not made your problem.
	//
	// Here rather than in Settings.Validate because internal/automod
	// imports internal/db, so db cannot import the compiler that knows what
	// a valid rule is. This handler is the only place both are visible, and
	// it is the only writer a person can reach.
	if !sameAutomodRules(stored.rules, settings.Automod.Rules) {
		if _, err := rulesFromSettingsStrict(settings.Automod); err != nil {
			return db.InvalidSettingsError{Err: err}
		}
	}
	// AND NO CELL MAY BE ARMED OVER A CHECKER THAT IS NOT THERE. See
	// newlyArmedOnUnconfigured.
	if err := newlyArmedOnUnconfigured(stored.on, settings.Automod); err != nil {
		return err
	}
	// AND NO MODEL CHECKER MAY BE SWITCHED ON UNTESTED, nor given a preset
	// or a category action this build does not have. See
	// newlyEnabledUntested and automodProviderProblems.
	if err := automodProviderProblems(settings.Automod); err != nil {
		return err
	}
	if err := protectionChangeProblems(stored.automod.Protection, settings.Automod.Protection); err != nil {
		return err
	}
	return newlyEnabledUntested(stored.automod, settings.Automod, s.store.AutomodTestPass)
}

// checkSettingsAgainstStored refuses what a save may not change: an ingest
// mode cleared back to unset, and uploads it introduces that are missing.
func (s *Server) checkSettingsAgainstStored(settings *db.Settings, stored storedSettings) error {
	// A save that touches the ingest section may not leave the mode unset.
	//
	// db.IngestUnset is storable on purpose — it is what a fresh install is
	// before anyone has chosen, and the migration writes it during DB open,
	// so the store cannot refuse it. But it is a starting state, never a
	// choice: nobody opens this form and decides on "none". Refusing it here
	// is what turns "no default" into "you have to pick", without which the
	// unset state would just be a silent no-ingest.
	//
	// Scoped to CLEARING a mode that was already chosen, not to every save
	// made before one is. The settings page PUTs the whole document, so
	// refusing any unset ingest would fail the first unrelated change an
	// operator makes on a fresh install — for a reason that has nothing to
	// do with what they touched. What forces the choice on a fresh install
	// is that nothing ingests until it is made, and the UI says so.
	if settings.Ingest.Mode == db.IngestUnset {
		var prev struct {
			Ingest struct {
				Mode db.IngestMode `json:"mode"`
			} `json:"ingest"`
		}
		if json.Unmarshal(stored.json, &prev) == nil && prev.Ingest.Mode != db.IngestUnset {
			return badRequestError{"choose an ingest mode: srt, rtmp or pull"}
		}
	}
	// The half of playlist validation that needs a filesystem.
	// Settings.Validate checks an item's SHAPE and cannot check its
	// existence -- internal/db has no uploads store and must not grow one --
	// so the "a missing upload is a settings error" rule is enforced here,
	// where the store already exists.
	//
	// Scoped to items this save INTRODUCES. An unrelated save must not be
	// refused because an upload some earlier item named has since been
	// deleted: the operator has no control that can clear it, and the
	// readiness gate keeps the playlist off air regardless. See
	// playlistUploadProblems.
	//
	// This is the one thing left inside the store's lock that touches
	// something outside the process: a MkdirAll and a Stat per introduced
	// item, on local disk. Bounded and short, unlike a network read, and
	// moving it out would mean either checking uploads against a document
	// that is not the one about to be stored or holding the check open
	// across the write. Recorded rather than claimed away.
	if err := s.playlistUploadProblems(settings.Failover.Playlist, stored.playlist); err != nil {
		return badRequestError{err.Error()}
	}
	// The same rule for the OTHER way a stored upload reaches an FFmpeg: a
	// pull source naming one. That path bypasses ffmpeg.ProbeFile's format
	// allowlist entirely, so a file this server was never allowed to inspect
	// must not be routed to air through it. #201.
	if err := s.pullSourceUploadProblems(*settings, stored.pullURL, stored.backupPullURL); err != nil {
		return badRequestError{err.Error()}
	}
	return nil
}

// keepIngestWithoutSource puts the stored ingest block back when a save
// changes it on an install with no source to write it through to, reporting
// that it did.
func (s *Server) keepIngestWithoutSource(settings *db.Settings, storedIngest db.IngestSettings) (bool, error) {
	// AND THE INGEST BLOCK ON AN INSTALL WITH NOWHERE TO PUT IT.
	//
	// settings.ingest is not read by anything any more: the engine takes
	// its ingest from the source row, and the write-through below is the
	// only thing that gives this half of the form an effect. With no source
	// there is nothing to write it through to, so an edit here would store,
	// answer 200, and change nothing -- on the DEFAULT tab of the settings
	// page, on a first-time operator's first screen. That is the exact bug
	// the write-through was added to fix, arriving again from the other
	// side, and it is the one this handler must never re-commit.
	//
	// So the stored block is PUT BACK and the handler refuses below. Two
	// things follow from doing it here rather than at the top:
	//
	//   - every other setting in the same document is saved. Recording,
	//     chat, automod, alerts and the listeners are all things an
	//     operator legitimately configures before creating a source, which
	//     is also why this route carries no requireSource.
	//   - nothing that has no effect is stored. Refusing without this line
	//     would leave the operator's dead ingest in the blob, and the form
	//     would redisplay it on the next load as though it had taken.
	//
	// Scoped to a CHANGE. The settings page PUTs the whole document, so a
	// save of anything else carries the ingest block along untouched, and
	// refusing that would make every unrelated setting unreachable until a
	// source exists.
	if !ingestEqual(storedIngest, settings.Ingest) {
		switch _, err := s.defaultSourceID(); {
		case err == nil:
		case errors.Is(err, db.ErrSourceNotFound):
			settings.Ingest = storedIngest
			return true, nil
		default:
			return false, err
		}
	}
	return false, nil
}

// settingsResponse is the stored settings plus what saving them just did.
//
// db.Settings is EMBEDDED rather than named, so its fields marshal at the top
// level exactly as they did before this existed. That is not a style choice:
// three UI pages do `setSettings(await api.putSettings(next))` and type the
// response as Settings, so moving the settings under a key would blank every
// form on the page the moment somebody saved. Adding a sibling field is
// additive and older clients ignore it.
type settingsResponse struct {
	db.Settings
	Version string                `json:"version,omitempty"`
	Reload  []engine.ReloadReport `json:"reload"`
}

// storedSettingsError is an error from PUT /settings that arrives after the
// document was stored: the usual {error, code} plus the version now stored.
// See failStored in handlePutSettings. apiError is embedded so the body is the
// shape every other refusal has, and a client that ignores `version` reads it
// exactly as before.
type storedSettingsError struct {
	apiError
	Version string `json:"version,omitempty"`
}

// ApplySettings pushes the stored settings into the running process: the log's
// time zone, chat retention and history, the YouTube allowance, automod and
// alert delivery. Boot calls it once after the server is built and the save
// handler calls it after every commit, so a setting that needs applying is
// listed here and nowhere else.
//
// A save that stores, returns 200 and changes nothing until somebody reboots
// the box is the silent no-op this list exists to prevent; the same goes for a
// boot that forgets what the last save applied.
func (s *Server) ApplySettings(settings db.Settings) {
	loc, err := resolveDisplayZone(settings.Display.TimeZone)
	if err != nil {
		s.log.Warn("display time zone does not resolve; logging in UTC",
			"zone", settings.Display.TimeZone, "err", err)
	}
	logtz.Set(loc)
	ApplyChatRetention(s.chat, settings.Chat)
	ApplyYouTubeQuota(s.chat, settings.Chat)
	// The shared allowance the sampler, the vertical read and the request
	// meter draw on: applied now, not at the next tick. The sampler itself is
	// NOT woken here -- a wake queued before AnalyticsLoop starts makes its first
	// sample skip the initial delay. handlePutSettings wakes it after a save.
	s.ytQuotaShared.SetLimits(settings.Chat.YouTubeQuotaUnits, settings.Chat.YouTubeQuotaReserve)
	// Rebuilding the automod engine is also what recompiles a changed rule.
	ApplyAutomod(AutomodApply{Hub: s.chat, Store: s.store, Box: s.box, Log: s.log, Settings: settings.Automod, Budget: s.automodBudget, SecondaryBudget: s.automodSecondaryBudget, Persist: s.automodState})
	ApplyAlertSettings(s.mgr, settings.Alerts)
}

// ApplyChatRetention pushes the stored bounds into a running Hub.
//
// Shared by the settings handler and startup so the two cannot disagree about
// what "0 hours" means, which is the sort of difference that only shows up as
// "my chat history vanished after a restart".
func ApplyChatRetention(hub *chat.Hub, c db.ChatSettings) {
	if hub == nil {
		return
	}
	// 0 hours is keep-forever, and a negative Duration is how the Hub spells
	// that. Converting through time.Duration(0) would mean "purge everything
	// older than now", which is the exact opposite.
	age := time.Duration(c.RetentionHours) * time.Hour
	if c.RetentionHours <= 0 {
		age = -1
	}
	hub.SetRetention(age, c.KeepMessages, time.Duration(c.PurgeMinutes)*time.Minute)
	// The in-memory ring is a separate bound from the stored one and is applied
	// here for the same reason: it decides what a browser connecting one second
	// after the save receives.
	hub.SetHistory(c.HistoryMessages)
}

// ApplyYouTubeQuota pushes the operator's stated daily allowance into every
// chat connection that paces against one.
//
// At startup it is a no-op by construction -- no adapter is attached yet, and
// chatAdapter reads the stored allowance when it builds one -- but it is called
// from ApplySettings at boot all the same, so boot and save stay one list.
//
// WHY THIS IS NOT SIMPLY READ WHEN NEEDED. The allowance is the denominator of
// the pacing calculation, and the thing that spends against it is a budget that
// also carries today's tally and reset time. Re-reading settings per poll would
// mean rebuilding that, losing the tally, and handing the operator a fresh
// allowance every time -- so the number is pushed and the spend is kept.
func ApplyYouTubeQuota(hub *chat.Hub, c db.ChatSettings) {
	// NO NIL CHECK HERE, unlike ApplyChatRetention above, and that asymmetry is
	// deliberate rather than an omission: Hub.SetQuota answers a nil receiver
	// itself, and a test in internal/chat pins that it does. A second check
	// here would be a line no test can fail -- mutating it away changed nothing,
	// which is the definition of a guard nobody is watching.
	hub.SetQuota(c.YouTubeQuotaUnits, c.YouTubeQuotaReserve)
}

// ApplyAlertSettings pushes the stored delivery policy into the running engines.
//
// Takes the Manager rather than a Notifier because there is one Notifier PER
// ENGINE and engines come and go with sources. Handing this a single Notifier
// would apply the setting to one programme and leave every other one — and
// every source added afterwards — on the old budget, which is a disagreement an
// operator has no way to see.
//
// Shared with startup, like ApplyChatRetention, so a fresh boot and a settings
// save cannot end up chasing a dead endpoint for different lengths of time.
func ApplyAlertSettings(mgr *engine.Manager, a db.AlertSettings) {
	if mgr == nil {
		return
	}
	mgr.SetAlertRetry(a.RetryAttempts)
}

// ------------------------------------------------------------- destinations

// engineForSource is the engine that owns one programme, and it exists because
// s.eng() is s.mgr.Default() -- engines[0] -- which is the RIGHT answer only on
// an install with one source.
//
// applyDestinationEnabled already carries the finding this generalises:
// "EVERY ENGINE, NOT THE DEFAULT ONE ... The bug is invisible on a single-source
// install, which is every development box." That fix swept every engine looking
// for a destination. This one goes straight to the owner, which is possible
// because db.Destination.SourceID names it and Manager.Engine keys the map by
// exactly that id.
//
// Returns nil when the source has no engine -- a row whose programme was
// deleted under a request, or a manager that has not reconciled yet. Callers
// must handle nil rather than dereference, which is why this hands back the
// engine instead of a value read off it.
func (s *Server) engineForSource(id *int64) *engine.Engine {
	if s == nil || s.mgr == nil || id == nil {
		return nil
	}
	return s.mgr.Engine(*id)
}

// sourceForDestination is the TRACK LAYOUT a destination's routing must be
// compiled against: its own programme's, never the default programme's.
//
// This is not a tidy-up. routing.Source carries Tracks, so compiling a
// destination's profile against another source's layout answers about an ingest
// that destination does not read. Two sources are two ingests and routinely
// differ -- a six-track OBS feed and a stereo camera -- so on a multi-source
// install the "Tracks 1, 2, 4 -> stereo" summary the dashboard renders was
// describing the wrong programme, or failing as a routingError for tracks that
// are perfectly present in the source that destination actually carries.
//
// The bool is SourceKnown's: false means nothing has been measured yet and the
// compile came off the placeholder layout, which the caller flags as
// provisional rather than withholding.
func (s *Server) sourceForDestination(sourceID *int64) (routing.Source, bool) {
	// Falls back to the nil-engine answer -- the placeholder layout, not known
	// -- which is exactly what s.eng() returned for an absent engine before.
	return s.engineForSource(sourceID).SourceKnown()
}

// ------------------------------------------------- naming the programme

// sourceParam is the query parameter a programme-scoped route reads, written
// once so that six routes cannot drift into six spellings of it.
const sourceParam = "source"

// parseSourceParam is the one reader of `?source=<id>`: named reports whether
// the request carried one, and a malformed or non-positive id is answered 400
// here, for every route that accepts the parameter.
func (s *Server) parseSourceParam(w http.ResponseWriter, r *http.Request) (id int64, named, ok bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(sourceParam))
	if raw == "" {
		return 0, false, true
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		writeErrorCode(w, http.StatusBadRequest, codeSourceRequired,
			`"`+sourceParam+`" must be a source id.`+s.availableSources())
		return 0, false, false
	}
	return id, true, true
}

// scopedEngine is the engine a request NAMES, and the point of it is what it
// refuses.
//
// #497: editing a track label while looking at programme 2 rewrote programme
// 1's ingest and restarted its live destinations. Every route in this family
// resolved its engine through s.eng() -- s.mgr.Default(), Engines()[0] --
// which is the right answer only on an install with one source. There was no
// click and no confirmation: a 500 ms debounce in the routing editor fired it,
// and the compile preview beside it was reading the same default engine, so
// the page showed a plausible answer for the wrong saved state.
//
// THE FALLBACK IS THE DEFECT, so it is removed exactly where it can be wrong.
// An install with one source (or none) has no other programme to hit and keeps
// the default, which is what every existing client sends -- the monitoring
// page, a script, a UI bundle older than this one. An install with two or more
// must say which, and is refused with source_required until it does. A route
// that cannot work out the programme now says "pick one" instead of picking
// programme 1.
//
// A QUERY PARAMETER rather than `sourceId` in the body, which is what
// requireNamedSource reads on a create: this has to serve GETs (/processes)
// and one POST whose body is a full-replacement routing.PresetOpts with no
// room for a field that is not a preset option. One spelling for every method
// is one thing to remember instead of two.
//
// Returns the engine, never nil when ok is true except on an install with no
// source at all -- the zero-source reads (/processes) answer for that state on
// purpose and must keep doing so, which is why the count of zero takes the
// same branch as the count of one rather than being refused here.
func (s *Server) scopedEngine(w http.ResponseWriter, r *http.Request) (*engine.Engine, bool) {
	id, named, ok := s.parseSourceParam(w, r)
	if !ok {
		return nil, false
	}
	if named {
		eng := s.engineForSource(&id)
		if eng == nil {
			// Named a programme that is not running: deleted under this
			// request, never created, or the manager has not reconciled yet.
			// Saying so beats acting on somebody else's programme, which is
			// the whole of #497.
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"source %d is not running, so there is nothing here to answer for it", id))
			return nil, false
		}
		return eng, true
	}

	n, err := s.store.CountSources()
	if err != nil {
		// The count is what makes the omission safe. Without it the choice
		// cannot be shown to be unambiguous, so it is not made.
		writeStoreError(w, err)
		return nil, false
	}
	if n > 1 {
		writeErrorCode(w, http.StatusBadRequest, codeSourceRequired,
			"this install runs several programmes, so this request must say which one it is "+
				`for: add "?`+sourceParam+`=<id>".`+s.availableSources())
		return nil, false
	}
	// engOrNil rather than eng: this now serves routes that carry no
	// requireSource and are reached on a build with no manager at all -- the
	// clip listing, the loudness read -- where eng() panics inside
	// Manager.Default before there is an engine to test. The answer is
	// identical everywhere else.
	if e := resolvedEngine(r); e != nil {
		return e, true
	}
	return s.engOrNil(), true
}

// availableSources is the "Available: 1 (Main), 2 (Studio B)." tail both
// source_required refusals carry, or "" when the list cannot be read.
//
// An operator meeting "say which programme" with no way to see the ids has been
// told to make a choice and not shown the options.
func (s *Server) availableSources() string {
	rows, err := s.store.ListSources()
	if err != nil || len(rows) == 0 {
		return ""
	}
	names := make([]string, 0, len(rows))
	for _, src := range rows {
		names = append(names, fmt.Sprintf("%d (%s)", src.ID, src.Name))
	}
	return " Available: " + strings.Join(names, ", ") + "."
}

func (s *Server) handleListDestinations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListDestinations()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// No single `src` here on purpose: it is resolved PER ROW below, because
	// each destination's routing must be compiled against the programme that
	// destination carries.

	// A read-scoped token gets the destination with its publish credentials
	// blanked. db.Destination has no MarshalJSON, so `{"destination": row}` is
	// a raw dump of every leaf -- streamKey, backupStreamKey, and for an audio
	// destination a url whose icecast://user:pass@ userinfo IS the credential.
	// See internal/api/redact.go for why this is a copy at the handler rather
	// than a property of the type.
	hide := readScopeCannotSeePublishTokens(r)

	// Each row is returned with its compiled routing, so the UI can render the
	// "Tracks 1, 2, 4 → stereo" summary and the generated filter string
	// without a second round trip.
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		shown := row
		if hide {
			safe := readSafeDestination(*row)
			shown = &safe
		}
		item := map[string]any{"destination": shown}
		src, srcKnown := s.sourceForDestination(row.SourceID)
		if c, err := routing.Compile(row.Profile, src); err == nil {
			item["routing"] = c
			// PROVISIONAL until something has been measured. Until then this is
			// compiled from the placeholder -- six stereo tracks that exist so
			// the editor has something to draw -- and reconcileOutputs refuses
			// to run that very graph. Handing it over unlabelled made the screen
			// and the process disagree, in the direction that makes the
			// placeholder look authoritative.
			//
			// Flagged, not withheld: configuring a destination before going live
			// is when most people configure them (see refuseIfSilent below).
			if !srcKnown {
				item["routingProvisional"] = true
			}
		} else {
			item["routingError"] = err.Error()
		}
		out = append(out, item)
	}
	principalVaryingResponse(w)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetDestination(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	row, err := s.store.GetDestination(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	shown := row
	if readScopeCannotSeePublishTokens(r) {
		safe := readSafeDestination(*row)
		shown = &safe
	}
	resp := map[string]any{"destination": shown}
	getSrc, getKnown := s.sourceForDestination(row.SourceID)
	// Compiled off the ORIGINAL row, not the redacted copy: the routing profile
	// carries no credential and compiling the copy would only invite a future
	// reader to wonder whether it differs.
	if c, err := routing.Compile(row.Profile, getSrc); err == nil {
		resp["routing"] = c
		if !getKnown {
			resp["routingProvisional"] = true
		}
	} else {
		resp["routingError"] = err.Error()
	}
	principalVaryingResponse(w)
	writeJSON(w, http.StatusOK, resp)
}

// ingestEqual compares two ingest blocks by value.
//
// Cheap rather than clever: the blocks are small and this runs once per
// settings save. It exists so an unrelated settings change -- a recording cap,
// a log level -- does not rewrite the source row and restart a live ingest for
// nothing.
func ingestEqual(a, b db.IngestSettings) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		// Cannot tell, so treat as different. A needless restart is visible and
		// recoverable; a change that silently did nothing is neither.
		return false
	}
	return bytes.Equal(x, y)
}

// refuseIfSilent rejects a profile that compiles to no audio against the ingest
// currently arriving.
//
// routing.Compile has always returned ErrNoAudio for this -- "every selected
// track is excluded by this destination's role policy" -- and every caller here
// wrote `if c, err := Compile(...); err == nil`, using the result and throwing
// the error away. So a destination that would publish silence saved cleanly and
// failed later, on air, where the operator cannot hear it.
//
// Only refuses when the source has actually been PROBED. With no stream
// arriving there is nothing to evaluate the profile against, and refusing then
// would make it impossible to configure a destination before going live --
// which is when most people configure them. Prove it wrong or allow it; never
// guess.
//
// It answers for an absent programme rather than assuming its caller's route
// carries requireSource. POST /destinations does; the point is that this is a
// SECOND read of the engine set, after the middleware's, and one read cannot
// speak for the other -- see engOrNil. The refusal is the middleware's, word
// for word, so a create that loses its programme between the two answers the
// same thing it would have answered an instant earlier rather than storing a
// destination and reporting a reconcile it never performed.
//
// IT TAKES THE PROGRAMME, and that is the whole of #527. The layout came off
// s.engOrNil() -- s.mgr.Default(), Engines()[0] -- so on a multi-source install
// this measured the wrong feed in both directions. A profile selecting a track
// that exists on programme 1 and not on programme 2 compiled to audio, passed,
// and went live carrying nothing; a perfectly good destination on programme 2
// was refused 400 naming a stream it does not read, with nothing the operator
// could change to satisfy it. Streaming silence is the failure this guard
// exists to prevent, so a guard pointed at another programme is worse than no
// guard: it reports on a feed nobody asked about.
//
// sourceForDestination is the same resolver the three sibling destination
// routes already use for exactly this question -- handleListDestinations,
// handleGetDestination and handleUpdateDestination all compile against the
// owning programme's layout. This is the fourth, and the only one of the four
// that refuses a write.
func (s *Server) refuseIfSilent(w http.ResponseWriter, sourceID *int64, profile routing.Profile) bool {
	// The install-wide question first, and it is a different one: with no
	// engine anywhere there is no programme to create anything on, which is the
	// middleware's refusal arriving a moment later. Keeping it off the
	// per-programme lookup below means "this install has no source" cannot be
	// confused with "the source you named is not running".
	if s.engOrNil() == nil {
		writeNoSource(w)
		return true
	}
	src, _ := s.sourceForDestination(sourceID)
	// No tracks means nothing has been probed yet, so there is nothing to
	// evaluate the profile against.
	if len(src.Tracks) == 0 {
		return false
	}
	if _, err := routing.Compile(profile, src); errors.Is(err, routing.ErrNoAudio) {
		writeError(w, http.StatusBadRequest,
			"this destination would carry no audio against the stream now arriving: "+
				err.Error()+". Streaming silence is the one failure this product exists to prevent, "+
				"so it is refused rather than saved.")
		return true
	}
	return false
}

// dropUnsendableSettings zeroes the platform-specific settings a destination
// cannot act on, and returns one line per thing it dropped.
//
// WHY IT CLEARS RATHER THAN REFUSES. A destination could reach this state
// through the dialog: picking YouTube, declaring COPPA, then switching the
// preset to Kick left the declaration in the form state, hidden -- the
// compliance panel renders only for the three platforms that have one -- and
// save() sent it anyway. So rows already carry compliance their platform will
// never transmit, and a 400 would make every one of them uneditable: there is
// no control in the dialog to clear a field it does not show.
//
// The reason this matters beyond tidiness is REACTIVATION. Compliance stored
// against a Kick destination is inert, because As[CompliancePusher](kick) is absent
// and the push skips it. Point that same destination back at YouTube and the
// declaration is live again -- a legal statement about who a programme is for,
// sent on behalf of an operator who last saw it in a form they abandoned.
//
// Clearing is therefore the repair, and the warning is what keeps it from
// being a silent one. Nothing here refuses a write.
//
// IT RETURNS AN ERROR because the account clause below has to READ the store,
// and a repair that cannot run is not a repair that may be skipped. Failing
// open on that one would leave the exact pairing it exists to make unstorable.
func (s *Server) dropUnsendableSettings(row *db.Destination) ([]string, error) {
	var accts []db.PlatformAccount
	if row.AccountID != nil {
		var err error
		if accts, err = s.store.ListPlatformAccounts(); err != nil {
			return nil, err
		}
	}
	return s.dropUnsendableSettingsAgainst(row, accts), nil
}

// dropUnsendableSettingsAgainst is the repair itself, given the account list
// it compares against: dropUnsendableSettings without the store read.
//
// IT EXISTS FOR THE NARROW WRITERS. db.UpdateDestinationIngest and
// db.UpdateDestinationExpertArgs hand their callback the row as it stands
// inside their transaction, and the repair has to run on THAT row, not on the
// snapshot a handler read before it went to the platform. The callback cannot
// read the store (the transaction holds the pool's only connection), so the
// caller lists the accounts first and passes them in.
func (s *Server) dropUnsendableSettingsAgainst(row *db.Destination, accts []db.PlatformAccount) []string {
	warnings := s.dropUnsendablePlatformSettings(row)
	if w := unlinkForeignAccount(row, accts); w != "" {
		warnings = append(warnings, w)
	}
	return warnings
}

// dropUnsendablePlatformSettings clears the settings a platform cannot send and
// returns a warning for each one it cleared.
func (s *Server) dropUnsendablePlatformSettings(row *db.Destination) []string {
	var warnings []string

	// Discovered through As[CompliancePusher], never a list of platform names: the
	// capability is what decides whether a value can be sent, and a second copy
	// of that knowledge here would be the copy that goes stale.
	//
	// A method on Server rather than a free function for one reason: the
	// capability has to be resolved through the SAME provider set the push
	// resolves it through, or a test can aim the push at a stub and leave this
	// answering for production.
	// The X chat controls ride in the same blob but are not compliance: they are
	// kept through this clearing on X and dropped on every other platform below.
	xControls := row.Compliance.X
	if _, ok := oauth.As[oauth.CompliancePusher](s.providers, row.Platform); !ok && !row.Compliance.Empty() {
		row.Compliance = db.Compliance{X: xControls}
		warnings = append(warnings, fmt.Sprintf(
			"Compliance settings were removed: %s has no compliance surface, so a "+
				"privacy or COPPA declaration stored here would never be sent — and "+
				"would apply again if this destination were pointed back at a platform "+
				"that has one.", row.Platform))
	}

	// The same shape, one platform wide. Crossposting and the donate button are
	// arguments to Facebook's live-video create call and mean nothing anywhere
	// else, so a destination that is not Facebook cannot act on them either.
	if row.Platform != db.PlatformFacebook && !row.Facebook.Empty() {
		row.Facebook = db.FacebookSettings{}
		warnings = append(warnings, fmt.Sprintf(
			"Facebook crossposting and donate settings were removed: they are "+
				"arguments to Facebook's broadcast create call and %s does not have one.",
			row.Platform))
	}

	// The X chat access mode and language, the same: only an X PUBLISH carries them.
	if row.Platform != db.PlatformX && !row.Compliance.X.Empty() {
		row.Compliance.X = nil
		warnings = append(warnings, fmt.Sprintf(
			"The X chat access mode and language were removed: they are sent only "+
				"when an X broadcast is published, and %s has no such step.", row.Platform))
	}

	// The go-live title, one platform wide too: an X PUBLISH and a YouTube live-now broadcast carry it. This is
	// the REPAIR for a value a platform switch carried over. A save that SETS a title on a platform that cannot
	// use it never gets here: refuseUnsendableGoLiveTitle answers 400 first, so a title is never dropped silently.
	if !db.TakesGoLiveTitle(row.Platform) && row.GoLiveTitle != "" {
		row.GoLiveTitle = ""
		warnings = append(warnings, fmt.Sprintf(
			"The go-live title was removed: it is sent only when an X or YouTube broadcast is "+
				"created, and %s takes its title from the go-live composer.", row.Platform))
	}

	// The pinned YouTube stream and the Studio Stream now switch mean nothing off YouTube.
	if y := row.Compliance.YouTube; row.Platform != db.PlatformYouTube && y != nil && y.OnlyForYouTube() {
		y.StreamID, y.StudioStreamNow, y.EventID, y.RebindEvent = "", false, "", false
		y.Description, y.Category, y.Projection360 = "", "", false
		if y.Empty() {
			row.Compliance.YouTube = nil
		}
		warnings = append(warnings, fmt.Sprintf(
			"The pinned YouTube stream and the Stream now switch were removed: only a YouTube destination reads them, "+
				"and %s does not.", row.Platform))
	}

	// The X go-live announcement setting, the same: only an X PUBLISH reads it.
	if row.Platform != db.PlatformX && row.XGoLiveTweet != "" {
		row.XGoLiveTweet = ""
		warnings = append(warnings, fmt.Sprintf(
			"The X go-live announcement setting was removed: it is read only when an "+
				"X broadcast is published, and %s posts no announcement.", row.Platform))
	}

	return warnings
}

// unlinkForeignAccount unlinks the destination's connected account when it is
// a different platform's account, and returns the warning that says so ("" when
// nothing was unlinked).
func unlinkForeignAccount(row *db.Destination, accts []db.PlatformAccount) string {
	if row.AccountID == nil {
		return ""
	}
	// THE CONNECTED ACCOUNT, AND WHOSE API ITS TOKEN IS SENT TO.
	//
	// account_id and platform are two independent columns and nothing compared
	// them. The pairing is not decorative: the consumers pick the API off the
	// DESTINATION's platform and the credential off the destination's account.
	// preannounce.go resolves As[ScheduledBroadcaster](d.Platform) and then calls
	// it with tokenFor(*d.AccountID).AccessToken; lifecycle.go tracks the same
	// two fields side by side and does the same thing. So a row saying
	// "platform: facebook, account: <a YouTube account>" sends a Google OAuth
	// bearer token to graph.facebook.com -- a live credential for one company
	// handed to another, in a header, unprompted, by a background sweep.
	//
	// WHERE THE PAIRING COMES FROM, WHICH IS NOT THE DIALOG. applyPreset in
	// ui/src/components/DestinationDialog.tsx calls setAccountId("none")
	// unconditionally on every preset change, and the picker offers an explicit
	// "Not linked" item, so the current dialog cannot produce this pairing at
	// all. What reaches here is a body from a direct API client -- which has no
	// dialog, no picker and no preset -- and a row already in the database,
	// written before anything compared the two columns.
	//
	// CLEARING RATHER THAN REFUSING, for the reason recorded at the top of this
	// function and one more of its own: the rows already mismatched in the
	// database would become permanently uneditable under a 400. Every PUT
	// decodes over the stored row, so the mismatch arrives at the write whether
	// or not the client mentioned it -- a rename would be refused, and there is
	// no request an operator could send that repairs the row instead. Clearing
	// is the only edit that ends the state. The warning is what stops it being
	// silent, and unlinking costs the operator only the automatic key refresh;
	// the URL and stream key already on the row are untouched, so the
	// destination keeps streaming exactly as it did.
	//
	// WHAT RUNG THIS REACHES, stated plainly because two earlier versions of
	// this comment overclaimed it. This is a check in ONE HELPER, not in the
	// store: db.CreateDestination and db.UpdateDestination will write the
	// mismatched pair for anyone who hands it to them.
	//
	// All four routes that write a destination call it --
	// handleCreateDestination, handleUpdateDestination, saveExpertArgs, and the
	// Facebook stream-key refresh in oauth_handlers.go. The last two call its
	// core, dropUnsendableSettingsAgainst, inside their narrow write, on the
	// row that write stores. The fourth was added last and is the reason the
	// previous draft said this held "by inspection": it wrote back a row it had
	// re-read, so a destination already carrying a mismatched account was saved
	// unrepaired every time somebody pressed Refresh stream key.
	//
	// A FIFTH ROUTE IS REFUSED BY A TEST rather than by a sentence asking
	// people to remember. TestEveryDestinationWriteIsRepairedFirst walks this
	// package and fails on a store.CreateDestination, store.UpdateDestination
	// or one of the narrow writers that also store these columns
	// (UpdateDestinationIngest, UpdateDestinationExpertArgs) in a function that
	// does not also call this helper or its core. That makes the
	// invariant rung 2 -- announced in CI -- where the sentence it replaced was
	// rung 0.
	//
	// Rung 1 means moving the comparison into db.UpdateDestination, so no
	// caller could express the pair at all. That is the right home for it. The
	// cost is that the store has no way to return a warning, so the repair
	// would go silent unless the store grew a warnings channel of its own --
	// and silent repair is what the comment above spends four paragraphs
	// arguing against.
	//
	// A destination whose account_id names no account is left alone on purpose.
	// That is not this mismatch, and the foreign key answers it: the store
	// refuses the write, and inventing a second answer here would only disagree
	// with it.
	// The whole list rather than GetPlatformAccount, because this question
	// is about the account's PLATFORM and nothing else. ListPlatformAccounts
	// returns rows with no token material on them, so the check that exists
	// to keep a token off the wrong wire never decrypts one itself.
	for _, a := range accts {
		if a.ID != *row.AccountID {
			continue
		}
		// An empty platform is read as custom, which is what the store is
		// about to default it to (CreateDestination and UpdateDestination
		// both do). Comparing the undefaulted value would make "" look like
		// a platform of its own in the sentence below.
		want := row.Platform
		if want == "" {
			want = db.PlatformCustom
		}
		// CUSTOM IS NOT A MISMATCH, and treating it as one would break the
		// only thing the link still does there.
		//
		// Nothing resolves a platform API off a custom destination. Every
		// capability lookup in oauth.Set keys on the platform and there is
		// no custom entry -- As[ScheduledBroadcaster], As[BroadcastLifecycler] and Get
		// all answer false -- so the pre-announce and lifecycle sweeps
		// skip the row entirely and no token is ever sent anywhere on its
		// behalf. The leak this clause exists to stop cannot happen here.
		//
		// The link, meanwhile, is load-bearing: handleRefreshStreamKey
		// picks the provider off acct.Platform, NOT off dest.Platform, so
		// "custom endpoint holding a YouTube account" is exactly the shape
		// that fetches a key for an ingest URL the operator pasted by hand.
		// All but four of the preset catalogue's entries save as custom, so
		// unlinking here would be the common case, not the corner one.
		if want == db.PlatformCustom {
			return ""
		}
		if a.Platform == want {
			return ""
		}
		row.AccountID = nil
		return fmt.Sprintf(
			"The connected account was unlinked: %q is a %s account and this "+
				"destination publishes to %s. The link decides which platform's API "+
				"receives that account's access token, so keeping it would send %s "+
				"credentials to %s. The URL and stream key already on this destination "+
				"are untouched; link a %s account if you want its key refreshed "+
				"automatically.",
			a.AccountName, a.Platform, want, a.Platform, want, want)
	}
	return ""
}

// destinationWrite is the stored state of a destination that a save is checked
// against, taken before a PUT's body is decoded over the row.
type destinationWrite struct {
	id          int64
	url         string
	captionMode string
	sourceID    *int64
	profileJSON []byte
}

func destinationBeforeWrite(d *db.Destination) destinationWrite {
	// Serialised rather than copied: decoding over a row reuses its slices'
	// backing arrays, so a shallow copy would change under the decode.
	p, _ := json.Marshal(d.Profile)
	var src *int64
	if d.SourceID != nil {
		v := *d.SourceID
		src = &v
	}
	return destinationWrite{id: d.ID, url: d.URL, captionMode: d.CaptionMode, sourceID: src, profileJSON: p}
}

// refuseBadDestinationWrite is the refusal list every save of a destination row
// goes through -- POST (prev nil) and PUT -- in one order, and it answers the
// refusal itself. A PUT is refused only for what it CHANGES: a row already
// holding a URL or profile these reject must stay renameable and switch-off-able.
//
//	captions   Facebook captions need the switch open; and are decided before a
//	           broadcast goes live, so a change while delivering is refused.
//	IVS        an Amazon IVS URL without /app cannot publish (refuseIVSWithoutApp).
//	silence    a profile that would carry no audio against its own programme's
//	           tracks (refuseIfSilent), which PUT did not run before.
func (s *Server) refuseBadDestinationWrite(w http.ResponseWriter, next *db.Destination, prev *destinationWrite) bool {
	stored := ""
	if prev != nil {
		stored = prev.captionMode
	}
	if prev == nil || next.CaptionMode != stored {
		if prev != nil && s.destinationLive(prev.id) {
			writeError(w, http.StatusConflict, "captions cannot change while this destination is live; stop it first")
			return true
		}
		if !captionModeAllowedNow(next.CaptionMode, stored, s.env.FacebookCaptions) {
			writeError(w, http.StatusBadRequest, captionFacebookRefusal)
			return true
		}
	}
	if (prev == nil || next.URL != prev.url) && refuseIVSWithoutApp(w, next.URL) {
		return true
	}
	if prev == nil || prev.silenceInputsChanged(next) {
		return s.refuseIfSilent(w, next.SourceID, next.Profile)
	}
	return false
}

// silenceInputsChanged reports whether the profile, or the programme it is
// compiled against, differs from what was stored.
func (p destinationWrite) silenceInputsChanged(next *db.Destination) bool {
	now, _ := json.Marshal(next.Profile)
	if !bytes.Equal(now, p.profileJSON) {
		return true
	}
	if (p.sourceID == nil) != (next.SourceID == nil) {
		return true
	}
	return p.sourceID != nil && *p.sourceID != *next.SourceID
}

// refuseUnsendableGoLiveTitle answers 400 when a save SETS a go-live title on a platform that never sends one, and
// reports that it did. Before this the write was repaired away by dropUnsendableSettings before Validate saw it,
// so PUT answered 200 and the title was silently gone. A title merely carried over by a platform switch is not
// "set by this save" (it equals the stored one) and is still cleared with a warning, so such a row stays saveable.
func refuseUnsendableGoLiveTitle(w http.ResponseWriter, next *db.Destination, stored string) bool {
	if next.GoLiveTitle == "" || next.GoLiveTitle == stored || db.TakesGoLiveTitle(next.Platform) {
		return false
	}
	writeError(w, http.StatusBadRequest, fmt.Sprintf(
		"a go-live title is sent only to X and YouTube; %s takes its title from the go-live composer", next.Platform))
	return true
}

// destinationWriteWarnings repairs what the platform cannot send
// (dropUnsendableSettings) and adds what its registry knows the destination
// contradicts -- most often an RTMP URL with no application path, which the far
// end refuses by dropping the connection rather than by saying anything. Advice
// only: Validate owns refusal. An edit is the likelier place for a URL to
// acquire the problem, since editing is where somebody pastes a fresh address.
func (s *Server) destinationWriteWarnings(row *db.Destination) ([]string, error) {
	warnings, err := s.dropUnsendableSettings(row)
	if err != nil {
		return nil, err
	}
	for _, w := range row.Warnings() {
		warnings = append(warnings, w.Detail)
	}
	return warnings, nil
}

// mintXSourceOnCreate fills an X destination's ingest URL and stream key from its
// linked account when the create names neither, and reports whether it answered
// the request instead (an error written, so the caller returns).
//
// With X Livestream on and an account linked, polyemesis creates the stream
// source itself (oauth.X.Ingest), so a create that leaves the paste fields empty
// is the intended shape, not an omission. The fetch is the one Refresh stream key
// makes, done here so the row is stored whole: Validate still requires an RTMP
// URL, and a row without one would never have been saveable to refresh.
//
// Everything else is left to the checks that follow. A closed gate, no linked
// account, or a URL or key the operator did type is not this function's case,
// except that a closed gate is refused here with its own copy rather than the
// bare "an RTMP URL is required", which would send the operator hunting for a
// field the gate is the reason for. The paste stays the fallback.
func (s *Server) mintXSourceOnCreate(w http.ResponseWriter, r *http.Request, row *db.Destination) bool {
	if row.Platform != db.PlatformX || row.AccountID == nil || row.Kind != db.DestRTMP ||
		strings.TrimSpace(row.URL) != "" || strings.TrimSpace(row.StreamKey) != "" {
		return false
	}
	if s.livestreamGate(db.PlatformX) != "open" {
		writeError(w, http.StatusBadRequest,
			"the server URL and stream key are required: "+oauth.ErrXLivestreamOff.Error()+
				". Paste both from X's producer tooling, or switch X Livestream on.")
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	acct, err := s.tokenFor(ctx, *row.AccountID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return true
	}
	if acct.Platform != db.PlatformX {
		writeError(w, http.StatusBadRequest, "this destination is X, and the linked account is "+string(acct.Platform))
		return true
	}
	provider, err := s.providers.Get(acct.Platform)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	}
	creds, err := s.store.GetPlatformCreds(s.box, acct.Platform)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, "developer credentials are missing for "+string(acct.Platform))
		return true
	}
	b, err := s.ingestFor(ctx, provider, creds.ClientID, acct, oauth.IngestOptions{})
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return true
	}
	row.URL, row.StreamKey = b.Ingest.URL, b.Ingest.Key
	return false
}

func (s *Server) handleCreateDestination(w http.ResponseWriter, r *http.Request) {
	var row db.Destination
	if !decodeJSON(w, r, &row) {
		return
	}
	row.ID = 0
	if p := row.PresetProblem(); p != "" {
		writeError(w, http.StatusBadRequest, p)
		return
	}
	if !s.requireNamedSource(w, row.SourceID) {
		return
	}
	// Expert mode is reachable only through its own routes. See
	// clearExpertArgs.
	clearExpertArgs(&row)
	if s.mintXSourceOnCreate(w, r, &row) {
		return
	}
	if refuseUnsendableGoLiveTitle(w, &row, "") || s.refuseBadDestinationWrite(w, &row, nil) {
		return
	}
	// Before the write, so what is stored is what the response describes.
	warnings, err := s.destinationWriteWarnings(&row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	created, err := s.store.CreateDestination(&row)
	if err != nil {
		// Not a plain 400: a body that names no source is the NORMAL shape,
		// and resolving it is the store's job, so "there is no source to
		// resolve" is the install's condition rather than a fault in what was
		// sent. See writeCreateError.
		writeCreateError(w, err)
		return
	}
	rw := s.reconcileNow(reconcileDestination)
	resp := map[string]any{"destination": created}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeMutation(w, http.StatusCreated, rw, resp)
}

// refuseIVSWithoutApp answers 400 for an Amazon IVS ingest URL (Kick, Twitch)
// whose application path is not /app, naming the URL that works, and reports
// whether it did.
//
// REFUSED, where every other registry finding is only a warning. AnalyseURL
// stays advisory because 11 of OBS's 540 ingest URLs really have no application
// path; an IVS host is not one of them, and services.IVSAppPathFix states why
// this one shape is provably unpublishable. The warning it replaces was a
// ten-second toast that appeared beside the success toast as the dialog closed
// -- and a Kick destination saved past it reported a TLS failure for ever after.
//
// HERE AND NOT IN Destination.Validate, on the pattern the caption switch set:
// checked on the save that introduces the URL. Validate also runs on every
// track-gain write and on UpdateDestinationMixes, so refusing there would make
// a row ALREADY holding this URL unsaveable -- no rename, no switch-off, and a
// batch mix change that touches it refused whole. Such a row is still told
// about it, by the warning on every save and by the reason on its card.
func refuseIVSWithoutApp(w http.ResponseWriter, raw string) bool {
	fix, wrong := services.IVSAppPathFix(raw)
	if !wrong {
		return false
	}
	writeError(w, http.StatusBadRequest, "this is an Amazon IVS ingest URL (Kick and Twitch both use them) "+
		"without the /app application path, so the stream key would be sent as the application name and "+
		"IVS would drop every connection. Use "+fix+" as the server URL, with the stream key in its own field.")
	return true
}

// putDestinationPlan is a PUT /destinations/{id} body decoded over the stored
// row and validated: what the save will write. The repair and its warnings
// (destinationWriteWarnings) stay in the handler beside the write, where
// TestEveryDestinationWriteIsRepairedFirst looks for them.
type putDestinationPlan struct {
	existing       *db.Destination
	storedSourceID *int64
}

// planDestinationUpdate reads the stored row, decodes the body over it and runs
// EVERY check the save can refuse on, writing the refusal to w and returning
// false when there is one. It is the ONE place those checks live: the handler
// calls it once before a key renewal (so a save that would be refused creates no
// live video) and again under trackGainMu for the write itself, so the two
// cannot drift.
func (s *Server) planDestinationUpdate(w http.ResponseWriter, id int64, body []byte) (*putDestinationPlan, bool) {
	existing, err := s.store.GetDestination(id)
	if err != nil {
		writeStoreError(w, err)
		return nil, false
	}
	// The programme the destination runs on before this save, read before the
	// decode below can move it: what it is running now is asked of that engine.
	storedSourceID := existing.SourceID
	// Decode over the existing row so a client sending only a routing profile
	// does not wipe the URL.
	saved := expertArgsOf(existing)
	// The stored values the write checks compare against, read BEFORE the decode
	// below writes over them, so a save that changes one can be told apart from
	// one that leaves it alone. See refuseBadDestinationWrite.
	before := destinationBeforeWrite(existing)
	// The stored go-live title and whether its X broadcast is on air, read
	// before the decode for the same reason: the body could name a phase too.
	storedGoLiveTitle := existing.GoLiveTitle
	storedXControls := xControlsKey(existing.Compliance.X)
	// The stored preset, so only a save that CHANGES it is checked: an id the
	// catalogue no longer has must not make the row unsaveable.
	storedPresetID := existing.PresetID
	// PRE_PUBLISHED counts as live here: the PUBLISH has already gone to X with
	// the title it carried, so a change now could not reach X either.
	xBroadcastLive := existing.Platform == db.PlatformX &&
		(strings.EqualFold(existing.Lifecycle.Phase, phaseLive) ||
			strings.EqualFold(existing.Lifecycle.Phase, phasePrePublished))
	if err := decodeJSONInto(body, existing); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	existing.ID = id
	if existing.PresetID != storedPresetID {
		if p := existing.PresetProblem(); p != "" {
			writeError(w, http.StatusBadRequest, p)
			return nil, false
		}
	}
	if refuseUnsendableGoLiveTitle(w, existing, storedGoLiveTitle) {
		return nil, false
	}
	if s.refuseBadDestinationWrite(w, existing, &before) {
		return nil, false
	}
	// X takes a title only when the broadcast is published, and has no write
	// that changes a running one, so a change saved now would never reach X.
	if xBroadcastLive && existing.GoLiveTitle != storedGoLiveTitle {
		writeError(w, http.StatusConflict, xTitleLiveRefusal)
		return nil, false
	}
	// The chat access mode and language travel on the same PUBLISH.
	if xBroadcastLive && xControlsKey(existing.Compliance.X) != storedXControls {
		writeError(w, http.StatusConflict, xControlsLiveRefusal)
		return nil, false
	}
	// Whatever the body said about expert arguments, the stored ones win. Only
	// the expert routes enforce the confirm step and the guard acknowledgement,
	// and decodeJSON's DisallowUnknownFields means these fields are accepted
	// here the moment they exist on the model — so a plain PUT carrying
	// extraOutputArgs would otherwise be a way around both.
	existing.ExtraInputArgs = saved.InputArgs
	existing.ExtraOutputArgs = saved.OutputArgs
	existing.ExpertAckReencode = saved.AckReencode

	return &putDestinationPlan{existing: existing, storedSourceID: storedSourceID}, true
}

// bodyEnables reports whether a PUT body asks for enabled:true. Lenient on
// purpose: the strict decode that follows is what refuses a bad body.
func bodyEnables(body []byte) bool {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	return json.Unmarshal(body, &req) == nil && req.Enabled != nil && *req.Enabled
}

func (s *Server) handleUpdateDestination(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	// The body is read BEFORE the lock below, so a slow client holds nothing.
	body, ok := readJSONBody(w, r)
	if !ok {
		return
	}

	// THE DESTINATION'S RENEWAL LOCK COMES FIRST, FOR EVERY PUT, before the row
	// is read. A start (or another PUT) that renewed the Facebook key and wrote
	// it holds this lock until its reconcile is done; a save that read the row
	// before that and wrote it afterwards would put the dead key back over the
	// fresh one and its reconcile would replace the live process with it. The
	// order is freshKey, then trackGainMu, and nothing takes freshKey while
	// holding trackGainMu.
	defer s.freshKey.lock(id)()

	// A SAVE THAT SWITCHES A DESTINATION ON IS A START, and it used to publish
	// with the stored key. Renewed here, with only the renewal lock held: the
	// Graph call can take 30s and trackGainMu below is install-wide, so holding
	// it across the call would stall every track gain, OBS level and routing
	// preset request behind one Facebook round trip. The fresh key is stored by
	// the renewal itself, so the read below sees it and the whole-row write
	// carries it.
	var keyWarning string
	if peek, perr := s.store.GetDestination(id); perr == nil && !peek.Enabled && bodyEnables(body) {
		// ONLY A SAVE THAT WILL SUCCEED RENEWS: a refused one would leave a live
		// video on the operator's page that nothing publishes to. The refusal
		// is written by the same check the write below runs.
		if _, ok := s.planDestinationUpdate(w, id, body); !ok {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), freshKeyTimeout)
		_, keyWarning = s.renewFacebookKeyLocked(ctx, id, false)
		cancel()
	}

	// SERIALISED WITH THE TRACK-GAIN ROUTE. Both are a read-modify-write of the
	// whole row: this one decodes over the stored row and writes all of it back,
	// so a mute that POST .../tracks/{n}/gain stored between this read and this
	// write was silently undone -- even by a PUT that never mentioned the
	// profile. Held through the reconcile, as the gain route holds it, so neither
	// request reads the other's live-level outcome as its own.
	//
	// A mutex rather than a row version with 409 on a stale write: a version only
	// protects a writer that sends it back, and neither the console nor the
	// Stream Deck plugin does today, so it would either leave their writes
	// unprotected or start refusing them. The one network call this can still
	// hold the lock across, fillFacebookBackupIngest, happens only on the save
	// that first turns on a Facebook backup ingest. The key renewal above does
	// NOT run under it.
	s.trackGainMu.Lock()
	defer s.trackGainMu.Unlock()

	plan, ok := s.planDestinationUpdate(w, id, body)
	if !ok {
		return
	}
	existing, storedSourceID := plan.existing, plan.storedSourceID

	// Deliberately AFTER the decode-over-existing above, because that is the
	// path that produces the state worth catching: a body carrying nothing but
	// {"platform":"kick"} leaves the stored compliance untouched, so the row
	// ends up on a platform that cannot send what it is holding without the
	// client ever mentioning compliance. Checking the request body instead of
	// the merged row would see nothing at all.
	warnings, err := s.destinationWriteWarnings(existing)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	// What is running for this destination before the write, so the answer
	// below is read back from what the reconcile did rather than predicted.
	runBefore := s.destinationRunBefore(id, storedSourceID, existing.SourceID)

	updated, err := s.store.UpdateDestination(existing)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if keyWarning != "" {
		warnings = append(warnings, keyWarning)
	}

	// THE BACKUP TOGGLE, TURNED ON AFTER THE BROADCAST EXISTS. #727.
	//
	// enable_backup_ingest is a CREATE parameter, so before this the only route
	// to a backup endpoint was Refresh key -- which starts a new live video and
	// discards the one this destination is configured against, with its comment
	// thread and its title. The remedy cost more than the problem.
	//
	// AFTER THE WRITE ABOVE, NOT BEFORE IT. This is a Graph call, and it used to
	// sit between the read at the top of this handler and the whole-row write,
	// so a stop, a key refresh or an expert save that landed while Facebook was
	// answering was written back over (trackGainMu serialises this route with
	// the gain and preset routes only). Now the operator's edit is stored at
	// once, and the endpoint Facebook hands back is added by a write of the
	// ingest columns alone. The reconcile below runs once, after both. Its
	// failure is a warning and never a refusal: a redundant feed that could not
	// be added leaves the destination going out on one path instead of two,
	// which is the state it was already in.
	updated, backupWarnings := s.addBackupIngestAfterSave(r.Context(), updated)
	warnings = append(warnings, backupWarnings...)

	// Reconcile restarts only this destination, and only if the change
	// actually affects its command line.
	rw := s.reconcileNow(reconcileDestination)

	resp := map[string]any{"destination": updated}
	if applied, reason := s.destinationApplied(id, updated.SourceID, runBefore, rw); applied != "" {
		resp["applied"] = applied
		if reason != "" {
			resp["reason"] = reason
		}
	}
	updSrc, updKnown := s.sourceForDestination(updated.SourceID)
	if c, err := routing.Compile(updated.Profile, updSrc); err == nil {
		resp["routing"] = c
		if !updKnown {
			resp["routingProvisional"] = true
		}
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeMutation(w, http.StatusOK, rw, resp)
}

// handleReorderDestinations persists dashboard order. It deliberately does not
// reconcile: position is display only and is not part of a destination's spec
// hash, so rearranging cards must never interrupt a live output.
func (s *Server) handleReorderDestinations(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.store.ReorderDestinations(req.IDs); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	rows, err := s.store.ListDestinations()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ids": ids})
}

// deleteDestinationRequest is DELETE /destinations/{id}'s optional body.
//
// Confirm is required only when the row carries a broadcast this process
// confirmed on air (testing or live). Deleting such a row is the "removed"
// reason in lifecycle.go, and the coordinator then sends `complete` -- terminal
// on YouTube. The UI's dialog was the only gate, and an admin API token never
// sees it. A row with nothing on air deletes with no body, as it always has:
// asking there would train every caller to send the confirmation by reflex,
// which is the one thing that makes it worthless where it counts.
type deleteDestinationRequest struct {
	Confirm bool `json:"confirm"`
}

func (s *Server) handleDeleteDestination(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	// READ BEFORE THE DELETE, because the question is about the row and about its
	// siblings, and after DeleteDestination neither the key nor the id ordering
	// that answers it exists any more. A row that does not exist falls through
	// to the delete's own 404. Any other failed read means the row's broadcast
	// state is unknown, so the delete needs the same confirmation a live row
	// does -- refused outright it would leave a row with unreadable JSON
	// undeletable, and deleting it is the remedy for that.
	//
	// It does NOT remove the platform's ingest stream, and the long comment at
	// noteOrphanedIngestStream says why that is the answer rather than a gap.
	body, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	var req deleteDestinationRequest
	// An absent body is the ordinary delete of a row with nothing on air, and
	// must stay that: acceptance scripts and e2e cleanups delete their own rows
	// this way. A body that IS present is decoded strictly, so a misspelt
	// "confirmed" is refused rather than read as silence.
	if len(body) > 0 {
		if err := decodeJSONInto(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	// What the delete could not take with it, said in the response. Empty in
	// the ordinary case, and then the body is exactly {"status":"deleted"}.
	var leftovers []string
	dest, err := s.store.GetDestination(id)
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		if !req.Confirm {
			writeError(w, http.StatusBadRequest, fmt.Sprintf(
				"destination %d could not be read (%v), so whether it is carrying a broadcast "+
					"is unknown, and deleting a live one ends that broadcast on the platform. "+
					`Repeat this request with a JSON body of {"confirm": true} once that is intended.`,
				id, err))
			return
		}
		dest, err = nil, nil
	}
	if dest != nil {
		// THE SAME PREDICATE endOrphan ACTS ON, so the question asked here is
		// exactly "will this delete end a broadcast" -- not a local notion of
		// "live" that could drift from what the coordinator then does.
		if endableFromPhase(dest.Lifecycle.Phase) && !req.Confirm {
			writeError(w, http.StatusBadRequest, fmt.Sprintf(
				"%q is carrying a broadcast in the %q phase, and deleting it ends that "+
					"broadcast on the platform -- a completed YouTube broadcast cannot return "+
					"to live. Repeat this request with a JSON body of "+
					`{"confirm": true} once that is intended.`,
				dest.Name, dest.Lifecycle.Phase))
			return
		}
		// The teardown shared with a programme delete: the note about a stranded
		// YouTube stream, and the platform events, while the row, its account
		// and its token still exist. See delete_cascade.go.
		leftovers = s.beforeDestinationsRemoved(r.Context(), []*db.Destination{dest}, time.Now())
		// A YouTube broadcast polyemesis created that never aired would stay a Public event on the channel.
		if note := s.deleteNeverAiredOnDestinationDelete(r.Context(), dest); note != "" {
			leftovers = append(leftovers, note)
		}
	}
	// DELETE CUTS a broadcast delay (#11): deleting is not a request to keep
	// airing what is buffered. Marked before the reconcile so no drain starts,
	// and cut after it for one already playing from an earlier stop.
	s.mgr.CutOnStop(id)
	prune, err := s.store.DeleteDestinationPruned(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// THE WORST CASE IN #709, and the reason this one is worth reading twice.
	// The row leaves the list and the response says "deleted" -- while the
	// FFmpeg child keeps publishing to a destination the console no longer
	// draws. Nothing else in the product could ever mention it again.
	rw := s.reconcileNow("the destination delete")
	s.mgr.CutDelay(id)
	leftovers = append(leftovers, s.afterDestinationsRemoved(prune)...)
	resp := map[string]any{"status": "deleted"}
	if len(leftovers) > 0 {
		resp["warnings"] = leftovers
	}
	writeMutation(w, http.StatusOK, rw, resp)
}

// destEffect is what one press of start or stop actually did to one row: the
// process state read back afterwards, and the two things that state cannot say
// on its own.
//
// It exists so the bulk pair in destinations_bulk.go can report per destination
// without a second implementation of the sentence below. See
// applyDestinationEnabled.
type destEffect struct {
	// State is the supervisor's word for the process, and HasProcess says
	// whether there was a process to ask.
	//
	// The two are separate because a zero supervisor.Status has an empty State,
	// so "" cannot distinguish "no process" from "a process whose state has not
	// been set" -- and the single-destination response has always emitted the
	// key for the second case.
	State      string
	HasProcess bool
	// Error is the destination's own fault text, empty when there is none.
	Error string
	// Warning is DestStatus.StopWarning: set only on a stop, and only when the
	// stop ended on the deadline arm. Empty means the child was reaped.
	Warning string
	// Found reports that the row appeared in the engine's snapshot. False for a
	// row the engine is not carrying, which is not a failure -- it is what a
	// destination on another source's programme looks like from here.
	Found bool
	// DrainingSeconds is set when the stop left a broadcast delay playing its
	// tail out (#11): the destination is still on the air for this long, and
	// ?now=true cuts it.
	DrainingSeconds float64
	// Cut reports that a delayed tail was discarded by this request.
	Cut bool
}

// destControl is the result of applyDestinationEnabled, carrying the two
// failures apart because they answer with different status codes: a store
// failure is about the row (404 for a missing one), a reconcile failure is
// about the pipeline (500).
type destControl struct {
	Effect       destEffect
	StoreErr     error
	ReconcileErr error
	// KeyWarning is set when a start needed a fresh Facebook stream key and
	// could not get one. The start went ahead. See facebook_fresh_key.go.
	KeyWarning string
}

// applyDestinationEnabled is the whole of what POST /destinations/{id}/start and
// POST /destinations/{id}/stop do to one destination: write the run/stop intent,
// reconcile the pipeline, and read the process state back.
//
// Factored out so the bulk routes are exactly N presses of the button an
// operator already has, driven from the same code, rather than a parallel
// implementation that can drift from it. Nothing here is bulk-specific; the
// pacing and the per-row reporting live entirely in destinations_bulk.go.
//
// cut is the broadcast-delay kill switch (#11): a stop that CUTS a delayed
// destination's buffered tail instead of letting it play out. It is marked
// before the reconcile, so the stop never starts a drain, and any drain already
// playing is cut after it -- a destination stopped earlier, now told "Stop now".
func (s *Server) applyDestinationEnabled(id int64, enabled, cut bool) destControl {
	cut = cut && !enabled
	if cut {
		s.mgr.CutOnStop(id)
	}
	// A NEW START OF AN ACCOUNT-LINKED FACEBOOK DESTINATION GETS A NEW LIVE
	// VIDEO FIRST: its stored key belonged to one that has ended. Before the
	// enable is written, so the reconcile below spawns FFmpeg with the fresh key
	// rather than the dead one. The destination's lock is held through that
	// reconcile, so a second start waits and finds the process up instead of
	// minting a second live video. See facebook_fresh_key.go.
	var keyWarning string
	if enabled {
		defer s.freshKey.lock(id)()
		ctx, cancel := context.WithTimeout(context.Background(), freshKeyTimeout)
		_, keyWarning = s.renewFacebookKeyLocked(ctx, id, false)
		cancel()
	}
	if err := s.store.SetDestinationEnabled(id, enabled); err != nil {
		return destControl{StoreErr: err}
	}
	if rw := s.reconcileNow(reconcileDestination); rw != "" {
		return destControl{ReconcileErr: errors.New(rw), KeyWarning: keyWarning}
	}
	var wasCut bool
	if cut {
		wasCut = s.mgr.CutDelay(id)
	}
	// The EFFECT, not just the intent.
	//
	// This used to answer {"enabled": true} the moment the row was written,
	// which is a statement about the database rather than about the stream. A
	// destination whose URL the platform refuses is enabled and not running,
	// and the UI, told only "enabled", drew it as started. Reading the process
	// state back means a success response is evidence that something happened.
	//
	// AND WHICH EFFECT (#209). "Reading the process state back" is only evidence
	// that something happened -- it is not evidence of WHICH thing, because
	// supervisor.stop() sets StateStopped on BOTH of its arms: the one where the
	// child was reaped, and the one where the deadline expired, SIGKILL was
	// issued and nobody waited. Those have different consequences for whoever
	// asked: the second means a process that may still be running is still
	// holding, and still publishing to, what this response has just declared
	// free. So a stop reports `reaped`, and says why when it is false.
	// EVERY ENGINE, NOT THE DEFAULT ONE. s.eng() is s.mgr.Default(), so on an
	// install with more than one source this read looked for the destination in
	// the wrong programme's engine, found nothing, and reported Found=false --
	// which the caller renders as "started" for an enable that failed and as a
	// clean stop for one that left a process holding the port. The bug is
	// invisible on a single-source install, which is every development box.
	var eff destEffect
	for _, d := range s.mgr.DestinationStatuses() {
		if d.ID != id {
			continue
		}
		eff.Found = true
		if d.Process != nil {
			eff.State, eff.HasProcess = string(d.Process.State), true
		}
		eff.Error = d.Error
		if !enabled {
			eff.Warning = d.StopWarning
		}
		if d.Delay != nil && d.Delay.Phase == engine.DelayDraining {
			eff.DrainingSeconds = d.Delay.DrainRemainingSeconds
		}
		break
	}
	eff.Cut = wasCut
	return destControl{Effect: eff, KeyWarning: keyWarning}
}

func (s *Server) setDestinationEnabled(w http.ResponseWriter, r *http.Request, enabled bool) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	// ?now=true is "Stop now": a delayed destination's buffered tail is cut,
	// not aired. Same route, same auth and scope as stop -- it can only ever
	// put less on the air. Parsed strictly: "now=yes" is refused rather than
	// silently read as a stop that airs what the operator meant to cut.
	cut := false
	if v := r.URL.Query().Get("now"); v != "" {
		b, perr := strconv.ParseBool(v)
		if perr != nil {
			writeError(w, http.StatusBadRequest, "now must be true or false")
			return
		}
		cut = b
	}
	ctl := s.applyDestinationEnabled(id, enabled, cut)
	if ctl.StoreErr != nil {
		writeStoreError(w, ctl.StoreErr)
		return
	}
	if ctl.ReconcileErr != nil {
		writeError(w, http.StatusInternalServerError, ctl.ReconcileErr.Error())
		return
	}
	resp := map[string]any{"enabled": enabled}
	if ctl.KeyWarning != "" {
		resp["warnings"] = []string{ctl.KeyWarning}
	}
	addDestinationEffect(resp, enabled, ctl.Effect)
	if ctl.Effect.Cut {
		resp["cut"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

// addDestinationEffect copies what the toggle did to the running process into
// the response, when the destination had one.
func addDestinationEffect(resp map[string]any, enabled bool, eff destEffect) {
	if !eff.Found {
		return
	}
	if eff.HasProcess {
		resp["state"] = eff.State
	}
	if eff.Error != "" {
		resp["error"] = eff.Error
	}
	if !enabled {
		resp["reaped"] = eff.Warning == ""
		if eff.Warning != "" {
			resp["warning"] = eff.Warning
		}
		if eff.DrainingSeconds > 0 {
			resp["drainingSeconds"] = eff.DrainingSeconds
		}
	}
}

func (s *Server) handleStartDestination(w http.ResponseWriter, r *http.Request) {
	s.setDestinationEnabled(w, r, true)
}

func (s *Server) handleStopDestination(w http.ResponseWriter, r *http.Request) {
	s.setDestinationEnabled(w, r, false)
}

func (s *Server) handleRestartDestination(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	// THE OWNING ENGINE, NOT THE DEFAULT ONE. s.eng() is s.mgr.Default(), so a
	// restart of a destination belonging to any programme but the first was
	// asked of an engine that has never heard of it: it answered "no such
	// destination", this handler turned that into a 500, and the destination
	// the operator was trying to restart carried on exactly as it was. On a
	// one-source install the two engines are the same object and nothing is
	// wrong, which is why this survived -- see applyDestinationEnabled, which
	// found the same shape on the enable path.
	row, err := s.store.GetDestination(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	eng := s.engineForSource(row.SourceID)
	if eng == nil {
		// The programme has no engine: deleted under this request, or the
		// manager has not reconciled yet. Saying so beats a nil dereference and
		// beats restarting somebody else's destination.
		writeError(w, http.StatusConflict, "the source this destination carries is not running")
		return
	}
	// A restart of a destination that is NOT publishing (held, failed or
	// stopped) while switched on is a new start: the live video its key
	// belonged to has ended. One whose process is up, filling or draining a
	// delay, or that is switched off, keeps its key. See facebook_fresh_key.go.
	defer s.freshKey.lock(id)()
	rctx, rcancel := context.WithTimeout(context.Background(), freshKeyTimeout)
	renewed, keyWarning := s.renewFacebookKeyLocked(rctx, id, true)
	rcancel()
	if renewed {
		// The process cycled by RestartDestination re-runs the spec it was
		// built with, so the new key would not reach it. A reconcile sees the
		// changed key and replaces the process, as Refresh stream key does.
		if rw := s.reconcileNow(reconcileDestination); rw != "" {
			writeError(w, http.StatusInternalServerError, rw)
			return
		}
	} else if err := eng.RestartDestination(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"status": "restarting"}
	if keyWarning != "" {
		resp["warnings"] = []string{keyWarning}
	}
	writeJSON(w, http.StatusOK, resp)
}

// -------------------------------------------------------------- routing API

// handleCompileRouting compiles a candidate profile without saving it.
//
// SCOPED, and #497 said this preview already was -- it was not. It compiled
// against the default engine's track layout like everything else in that
// family, which is worse here than a wrong number: the preview is the page's
// claim that the graph shown is the graph that will run, and on a
// multi-source install it was describing a different programme's ingest.
func (s *Server) handleCompileRouting(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	var req struct {
		Profile routing.Profile `json:"profile"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Profile.ApplyDefaults()

	// This backs the live filter-string preview in the routing editor: the
	// user sees exactly what their checkboxes compile to, before saving.
	res, err := routing.Compile(req.Profile, eng.Source())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   err.Error(),
			"profile": req.Profile,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routing": res, "profile": req.Profile})
}

// handleListPresets serves the catalogue and the generic OBS-convention
// defaults. For a programme it also serves "roleDefaults": the defaults moved
// onto the tracks that programme's annotations name (routing.DefaultPresetOptsFor),
// which is what a bodyless apply uses. Named by ?source=; unnamed it is the one
// programme of a single-source install, and absent when several make the
// choice ambiguous -- the route has never refused for lack of one, and a
// malformed or unknown ?source= leaves the field out rather than refusing.
func (s *Server) handleListPresets(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"presets":  routing.Presets(),
		"defaults": routing.DefaultPresetOpts(),
	}
	// Never a refusal: this route has always ignored ?source=, so a malformed
	// or unknown one only leaves the derived field out.
	var id int64
	if raw := strings.TrimSpace(r.URL.Query().Get(sourceParam)); raw != "" {
		id, _ = strconv.ParseInt(raw, 10, 64)
	} else if n, err := s.store.CountSources(); err == nil && n == 1 {
		id, _ = s.defaultSourceID()
	}
	if id > 0 {
		if row, err := s.store.GetSource(id); err == nil {
			out["roleDefaults"] = routing.DefaultPresetOptsFor(s.sourceOfRow(row))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// sourceOfRow is the track layout and annotations a programme's presets are
// derived from: the running engine's when there is one, otherwise the
// placeholder layout carrying the annotations stored on the source row.
func (s *Server) sourceOfRow(row *db.Source) routing.Source {
	if e := s.engineForSource(&row.ID); e != nil {
		return e.Source()
	}
	return routing.DefaultSource().WithAnnotations(row.Ingest.Annotations)
}

// handleApplyPreset compiles one of the catalogue's mixes against this
// programme's ingest.
//
// Scoped through the query rather than the body: the body is a
// FULL-REPLACEMENT routing.PresetOpts (see below) and has no room for a field
// that is not a preset option. Same family as #497 -- a preset applied against
// the default programme's track layout picks track indices out of an ingest the
// destination does not read.
func (s *Server) handleApplyPreset(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	// A body is optional: without one the defaults apply, derived from this
	// programme's track roles (routing.DefaultPresetOptsFor) exactly as /apply
	// and the OBS bridge derive them; GET /routing/presets?source= serves them
	// under "roleDefaults".
	//
	// Raw OBS-convention defaults used to apply here, and before that nothing.
	// The old code started from `var opts routing.PresetOpts`,
	// so a bodyless apply ran with every track index at Go's zero value, and
	// "mic only" compiled [0:a:0] -- the full mix -- while the catalogue two
	// routes away advertised micTrack 2. The advertised value and the applied
	// value disagreed, and only a client that sent a body ever got the one it
	// was promised.
	opts := routing.DefaultPresetOptsFor(eng.Source())

	// Read the body unconditionally rather than gating on Content-Length.
	// A chunked request has ContentLength -1 WHATEVER it is carrying, so the
	// old `r.ContentLength > 0` guard silently discarded a preset body that
	// was really there and applied the defaults instead.
	body, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	if len(bytes.TrimSpace(body)) > 0 {
		// FULL REPLACEMENT, not a patch over the defaults. A body means the
		// client is stating every option it cares about, and an omitted field
		// has always meant zero: {"micTrack":1} selects track 2 and leaves
		// cleanTrack at 0, not at the advertised 1. Decoding on top of the
		// defaults would quietly change what every existing partial body
		// means, which is a larger break than the one being fixed.
		opts = routing.PresetOpts{}
		if err := decodeJSONInto(body, &opts); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	profile, err := routing.ApplyPreset(presetParam(r), eng.Source(), opts)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := routing.Compile(profile, eng.Source())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profile": profile, "routing": res})
}

// ------------------------------------------------------- destination presets

// handlePlatformPresets returns the platform destination catalogue: the
// transport, the ingest URL template and the notes for every platform we can
// describe, grouped for a picker that has to stay navigable at thirty entries.
//
// It is a static catalogue served over HTTP rather than baked into the UI so
// that scripted setups and any other client get the same answer the dialog
// gets, and so a preset can be corrected without shipping a new bundle.
//
// Presets carry no bitrate or resolution numbers — those belong to renditions,
// where they are already offered with a disclaimer. What they do carry is a
// URL that is either documented or an obvious {placeholder} template, and an
// empty URL wherever the platform issues its ingest per account or per event.
// The disclaimer travels with the payload because a preset the operator was
// not warned about is a preset they will trust further than we can.
func (s *Server) handlePlatformPresets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"presets":    db.DestinationPresets(),
		"groups":     db.PresetGroups(),
		"disclaimer": db.PlatformPresetDisclaimer,
	})
}

// handlePlatformCapabilities serves the honest capability matrix: per platform,
// whether polyemesis can sign in, fetch the stream key, push metadata, read and
// send chat, moderate, and report viewers.
//
// It sits beside the preset catalogue rather than inside it because the two
// answer different questions. A preset says "here is the URL to type"; the
// matrix says "here is what you get after you have typed it", which is what
// somebody deciding whether to spend an evening on Meta's App Review actually
// needs. Joining them by preset id lets the destination dialog show both.
//
// Nothing on this endpoint gates anything. Unverified capabilities are reported
// as unverified and still attempted — see the sourcing rule in
// internal/oauth/capabilities.go.
func (s *Server) handlePlatformCapabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"platforms": oauth.PlatformCapabilities(),
		"columns":   oauth.CapabilityColumns(),
		"support":   oauth.SupportLegend(),
		"tiers":     oauth.TierLegend(),
	})
}

// handlePlatformRegistry serves the platform registry (internal/platform) as
// clients read it: the names, the stored value, which platforms carry
// destinations and chat, and the ingest and title rules a client applies to what
// an operator types. It is the same description the console is built against
// (ui/src/lib/contract/wire.generated.ts), so a scripted client does not need a
// table of its own either. Public facts only: nothing here is per install.
func (s *Server) handlePlatformRegistry(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, platform.Describe())
}

// ---------------------------------------------------------------- recordings

// recordingView is a recording as the list serves it: the row, and whether
// its chat was saved beside it (see recording.writeChatSidecars).
type recordingView struct {
	db.Recording
	ChatSaved bool `json:"chatSaved"`
}

func (s *Server) handleListRecordings(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.ListRecordings()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	mgr := s.recordings()
	out := make([]recordingView, len(recs))
	for i, rec := range recs {
		out[i] = recordingView{Recording: rec, ChatSaved: mgr.HasChatSidecar(rec.Filename)}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRecordingUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := s.recordings().Usage()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	usage.Storage = s.storageVerdict()
	writeJSON(w, http.StatusOK, usage)
}

func (s *Server) handleDeleteRecording(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	if err := s.recordings().Delete(id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleDownloadRecording(w http.ResponseWriter, r *http.Request) {
	id, err := idParam(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, errInvalidID)
		return
	}
	rec, err := s.store.GetRecording(id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// Resolve confines the path to the recordings directory; the filename
	// originates from a database row and is never trusted as a path.
	path, err := s.recordings().Resolve(rec.Filename)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "recording file is missing from disk")
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	w.Header().Set("Content-Type", "video/x-matroska")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=%q", filepath.Base(rec.Filename)))
	// ServeContent gives us range requests, so a partially downloaded
	// multi-gigabyte segment can be resumed.
	http.ServeContent(w, r, rec.Filename, stat.ModTime(), f)
}

// ---------------------------------------------------------------- processes

// processSummary and processDetail are what these two endpoints say about a
// process. They are named rather than inlined so that what leaves the API can
// be asserted directly, without standing up an engine to own a process first --
// which is why this was the one egress path where nobody noticed the redaction
// policy was not being applied.
//
// Neither reads Args(). CommandString and Logs are the masked renderings;
// Args() is the raw argv, and on a destination it carries the stream key and,
// with backup ingest on, the backup key as well.
func processSummary(p *supervisor.Process) map[string]any {
	return map[string]any{
		"status":  p.Status(),
		"command": p.CommandString(),
	}
}

func processDetail(name string, p *supervisor.Process) map[string]any {
	return map[string]any{
		"name":    name,
		"command": p.CommandString(),
		"lines":   p.Logs(),
	}
}

// handleListProcesses and handleProcessLogs are the #497 sibling with no id of
// its own to be scoped by.
//
// A process is named "ingest", "recorder", "preview", "meters" -- IDENTICALLY
// in every engine, because the name says what the child does and not which
// programme it does it for. So a request for programme 2's FFmpeg log matched
// programme 1's process and served it, and nothing in the answer said which
// programme it came from: an operator diagnosing a failing broadcast was
// reading a healthy one's log. Naming them per source would fix it at the
// source but the names are the engine's and the supervisor's, not this
// package's; scoping the request is the half that fits here, and it refuses
// rather than answering for the wrong programme.
func (s *Server) handleListProcesses(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	procs := eng.Processes()
	out := make([]map[string]any, 0, len(procs))
	for _, p := range procs {
		out = append(out, processSummary(p))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleProcessLogs(w http.ResponseWriter, r *http.Request) {
	eng, ok := s.scopedEngine(w, r)
	if !ok {
		return
	}
	// Unescaped by hand because chi routes on RawPath whenever it differs from
	// Path, so URLParam hands back the still-encoded segment. Every process
	// whose name contains a colon — "dest:1", "rendition:2", "playout:source" —
	// arrives here as "dest%3A1" and matches nothing. A name that will not
	// unescape is compared as it arrived rather than rejected: the answer is a
	// 404 either way, and there is no reason to have two ways of saying it.
	name := chi.URLParam(r, "name")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	for _, p := range eng.Processes() {
		if p.Name() == name {
			writeJSON(w, http.StatusOK, processDetail(name, p))
			return
		}
	}
	writeError(w, http.StatusNotFound, "no such process")
}

// ---------------------------------------------------------------------- HLS

// hlsSourceHandler serves ONE source's preview, at /hls/{source}/...
//
// Source-qualified because the preview is a filesystem resource and there is one
// engine per source: while every engine shared a directory, the one that became
// default deleted the live playlist of the one it replaced. See Config.HLSDirFor.
//
// The engine is resolved per request rather than captured, because which engines
// exist changes as sources are created and removed.
func (s *Server) hlsSourceHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(chi.URLParam(r, "source"), 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		e := s.mgr.Engine(id)
		if e == nil {
			// A source that does not exist, or one whose engine has not been
			// built yet. 404 rather than 400: to a player this is the same
			// "nothing here yet" it already retries through, and a deleted
			// source should not read as a client error to a tab left open.
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			e.PreviewRequested()
		}
		http.StripPrefix("/hls/"+strconv.FormatInt(id, 10)+"/",
			http.FileServer(http.Dir(s.cfg.HLSDirFor(id)))).ServeHTTP(w, r)
	})
}

func (s *Server) hlsHandler() http.Handler {
	return http.StripPrefix("/hls/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The playlist is rewritten every segment; caching it would freeze the
		// preview a few seconds after it starts.
		w.Header().Set("Cache-Control", "no-store")

		// READ ONCE. Two calls to engOrNil are two different engine sets -- the
		// last source can be deleted between them -- so the playlist poke and
		// the directory must come from the same answer, or they can disagree
		// about which source this request is for.
		//
		// The nil branch is not hypothetical: /hls is registered outside
		// /api/v1, and Dashboard.tsx mounts PreviewPlayer before GET /settings
		// has answered, so on an install with no source this is one of the first
		// requests the browser makes. PreviewRequested is a mutation and must
		// keep panicking on a nil receiver, so the check is here.
		e := s.engOrNil()

		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			// The encoder is on-demand, and playlist polling is what keeps it
			// alive. Only the playlist counts: a player can keep pulling
			// segments from a manifest it already holds, so segment requests
			// are not evidence anyone is still watching a live stream.
			//
			// A request that starts the encoder is answered 404 below, since
			// ffmpeg has not written the playlist yet. hls.js retries a failed
			// manifest load, so the player recovers within a segment or two.
			if e != nil {
				e.PreviewRequested()
			}
		}

		// Resolved per request rather than captured: the default source can
		// change under a running server, and a directory fixed at construction
		// would go on serving the source it happened to start with.
		//
		// Falling through to the file server rather than refusing when there is
		// no engine: the directory is real and possibly non-empty, and a 404 for
		// a playlist nothing is writing is the same answer a live install gives
		// in the seconds before the encoder starts.
		dir := s.cfg.HLSDir()
		if e != nil {
			dir = s.cfg.HLSDirFor(e.SourceID())
		}
		http.FileServer(http.Dir(dir)).ServeHTTP(w, r)
	}))
}

// requireNamedSource refuses a create whose body does not say which programme
// the new thing belongs to.
//
// THE SERVER USED TO CHOOSE, AND THAT IS THE BUG THIS CLOSES.
// db.CreateDestination and db.CreateRendition fill an omitted source_id with
// DefaultSourceID(), which is the first source by id. On a one-source install
// that is the only possible answer and no choice was ever made. On an install
// with several it is a coin flip the operator neither made nor saw: the
// destination is created, attached to a programme nobody picked, and nothing on
// screen says which. It then carries the wrong feed, or sits idle while its
// intended programme streams without it.
//
// The store keeps its fallback -- it is reached by a hundred test fixtures that
// legitimately mean "on the default source", and by nothing else once this
// guard is in front of the two handlers that serve real clients. The rule
// belongs HERE, at the boundary where a human or a client omits a choice,
// rather than in the store, where the callers are our own and have already
// decided.
//
// The refusal names the programmes to choose from. A 400 that says "sourceId is
// required" tells an operator what they failed to type; one that lists the
// sources tells them what to type instead, which is the difference between a
// validation message and a usable one.
func (s *Server) requireNamedSource(w http.ResponseWriter, id *int64) bool {
	if id != nil && *id != 0 {
		return true
	}
	msg := "this create must say which source it belongs to: set \"sourceId\"." + s.availableSources()
	writeErrorCode(w, http.StatusBadRequest, codeSourceRequired, msg)
	return false
}

// resolveDisplayZone resolves the configured display zone. An empty zone is
// UTC; a zone that does not load is UTC plus the error, for the caller to say.
//
// Settings.Validate has already refused a zone that cannot be loaded, so the
// error is only reachable if the two disagree (a host without tzdata, say).
func resolveDisplayZone(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC, err
	}
	return loc, nil
}

// sameAutomodRules reports whether two rule lists are identical.
//
// Field by field rather than reflect.DeepEqual: AutomodRule is a flat struct of
// comparable fields, and a DeepEqual here would start silently returning false
// the day somebody adds a slice to it -- turning "the operator did not touch
// the rules" into "refuse the save", which is the exact brick this comparison
// exists to prevent.
func sameAutomodRules(a, b []db.AutomodRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// checkSentAutomodFields applies db.CheckAutomodFields to the automod object a
// settings PUT carries, if it carries one. Called after decodeJSONInto, so the
// body is already known to be one well-formed object; an absent or null
// automod is the client not touching the section, and passes.
func checkSentAutomodFields(body []byte) error {
	var sent struct {
		Automod json.RawMessage `json:"automod"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		return badRequestError{"invalid request body: " + err.Error()}
	}
	if len(sent.Automod) == 0 || string(sent.Automod) == "null" {
		return nil
	}
	if err := db.CheckAutomodFields(sent.Automod); err != nil {
		return badRequestError{"invalid request body: " + err.Error()}
	}
	return nil
}

// captionFacebookRefusal is what the operator reads when a Facebook caption mode
// is asked for while its switch is closed. It names the switch, because "not
// allowed" alone sends the operator looking in the wrong place.
const captionFacebookRefusal = "Facebook captions are behind a provisional switch: set " + startupenv.FacebookCaptionsVar + "=1 on the server to turn them on"

// captionModeAllowedNow reports whether a save may store the caption mode it
// names. Only a save that turns Facebook captions ON (the mode is facebook_sei
// and the stored mode was not) is refused while the switch is closed. A row that
// already had it keeps saving, so closing the switch never strands an edit.
//
// The switch is passed as a parameter rather than read here, so the decision is
// testable without the process environment; the handlers pass the startup
// environment's FacebookCaptions.
func captionModeAllowedNow(mode, stored string, switchOpen bool) bool {
	if mode != "facebook_sei" || mode == stored {
		return true
	}
	return switchOpen
}

// mqttInstanceForThisInstall is a stable per-install MQTT instance name:
// "polyemesis-" and six hex digits derived from this install's own key, under
// a label of its own so it says nothing about the key or any other use of it.
func (s *Server) mqttInstanceForThisInstall() string {
	if s.box == nil {
		return ""
	}
	return fmt.Sprintf("%s-%x", db.DefaultMQTTInstance, s.box.Derive("mqtt-instance")[:3])
}

// xControlsKey is a comparable form of an X chat access mode and language, so a
// save that changes either can be told from one that leaves them alone. Empty
// and nil are the same key.
func xControlsKey(x *db.XBroadcastControls) string {
	if x.Empty() {
		return ""
	}
	opt := "-"
	if x.ChatOption != nil {
		opt = strconv.Itoa(*x.ChatOption)
	}
	return opt + "|" + strings.TrimSpace(x.Locale)
}
