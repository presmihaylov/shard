package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/services/api"
	"github.com/presmihaylov/shard/services/sandbox"
)

// parkingLifecycle parks with a fixed result and logs one line, as the daemon's lifecycle does.
type parkingLifecycle struct {
	*fakeLifecycle
	result sandbox.ParkResult
	err    error
}

func (p parkingLifecycle) Park(_ context.Context, report func(string)) (sandbox.ParkResult, error) {
	report("park: 2 parked, 1 stuck, 3 skipped")

	return p.result, p.err
}

func parkOn(t *testing.T, verbs api.Lifecycle) (*httptest.ResponseRecorder, string) {
	t.Helper()

	s := seed(t)
	var out bytes.Buffer
	handler := api.NewHandler("v-test", fakeProcess{}, s.repo, nil, verbs, s.stores, s.egress, nil, nil, &out)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v0/daemon/park", nil))

	return w, out.String()
}

func TestParkAnswersTheCountsAndLogsTheLine(t *testing.T) {
	counts := sandbox.ParkResult{Parked: 2, Stuck: 1, Skipped: 3}
	w, logged := parkOn(t, parkingLifecycle{fakeLifecycle: seed(t).verbs, result: counts})

	var got sandbox.ParkResult
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatalf("park answered %d %s, %v; want 200 with the counts", w.Code, w.Body, err)
	}
	if got != (sandbox.ParkResult{Parked: 2, Stuck: 1, Skipped: 3}) {
		t.Errorf("park answered %+v, want 2 parked, 1 stuck, 3 skipped", got)
	}
	if !strings.Contains(logged, "park: 2 parked, 1 stuck, 3 skipped") {
		t.Errorf("the daemon log holds %q, want the park's line", logged)
	}
}

// A list that fails after an earlier pass parked some leaves the sweep incomplete, so the unit fails all the same.
func TestAParkWhoseListFailedFails(t *testing.T) {
	counts := sandbox.ParkResult{Parked: 2}
	w, _ := parkOn(t, parkingLifecycle{fakeLifecycle: seed(t).verbs, result: counts, err: errors.New("read /var/lib/shard/sandboxes: input/output error")})

	if w.Code != http.StatusInternalServerError {
		t.Errorf("park answered %d %s, want 500", w.Code, w.Body)
	}
}

func TestAParkedDaemonRefusesAStartWithAConflict(t *testing.T) {
	s := seed(t)
	s.verbs.err = &sandbox.ParkedError{}

	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v0/sandboxes/web/start", nil))

	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "the host is shutting down") {
		t.Errorf("the start answered %d %s, want 409 naming the shutdown", w.Code, w.Body)
	}
}
