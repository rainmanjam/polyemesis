package api

import (
	"net/http"
	"strings"
	"sync"

	"github.com/rainmanjam/polyemesis/internal/db"
	"github.com/rainmanjam/polyemesis/internal/keytest"
)

// keyTestState is what the stream-key test keeps on the Server.
type keyTestState struct {
	// keyTesting allows one test at a time on the install.
	keyTesting sync.Mutex
	// Test seams, nil and "" in production. Nothing a request carries reaches
	// either, so the API cannot point a test, and the key, anywhere but the
	// destination's own Twitch server.
	keyTestTarget func(target string) string
	keyTestFFmpeg string
}

// handleTestStreamKey serves POST /destinations/{id}/test-key: does Twitch
// accept this destination's stream key? See internal/keytest.
//
// NOTHING HERE LOGS OR ANSWERS WITH THE TARGET OR WITH FFMPEG'S WORDS. Both
// carry the stream key.
func (s *Server) handleTestStreamKey(w http.ResponseWriter, r *http.Request) {
	_, row, ok := s.expertDestination(w, r)
	if !ok {
		return
	}
	if !s.keyTesting.TryLock() {
		writeError(w, http.StatusConflict, "another stream key test is running; wait for it to finish")
		return
	}
	defer s.keyTesting.Unlock()

	live, err := s.streamKeyInUse(row)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if live {
		writeError(w, http.StatusConflict, "this stream key is in use; stop the destination before testing it")
		return
	}
	target, err := keytest.Target(row)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.keyTestTarget != nil {
		target = s.keyTestTarget(target)
	}
	bin := s.keyTestFFmpeg
	if bin == "" {
		if t := s.mgr.Tools(); t != nil {
			bin = t.FFmpeg
		}
	}
	// The request's own context: closing the page kills the FFmpeg.
	verdict, err := keytest.Run(r.Context(), bin, target)
	if err != nil {
		s.log.Warn("stream key test could not run", "destination", row.ID)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("stream key test finished", "destination", row.ID, "result", string(verdict))
	writeJSON(w, http.StatusOK, map[string]string{"result": string(verdict)})
}

// streamKeyInUse reports whether row, or another destination holding the same
// stream key, is publishing or about to.
func (s *Server) streamKeyInUse(row *db.Destination) (bool, error) {
	if s.destinationInUse(row.ID) {
		return true, nil
	}
	if row.StreamKey == "" {
		return false, nil
	}
	rows, err := s.store.ListDestinations()
	if err != nil {
		return false, err
	}
	// The part before any "?": "key" and "key?bandwidthtest=true" are one key.
	bare := func(k string) string { k, _, _ = strings.Cut(k, "?"); return k }
	for _, other := range rows {
		if other.ID != row.ID && bare(other.StreamKey) == bare(row.StreamKey) && s.destinationInUse(other.ID) {
			return true, nil
		}
	}
	return false, nil
}
