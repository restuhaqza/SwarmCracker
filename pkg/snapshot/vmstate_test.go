package snapshot

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The exported run-state surface (SBX-062, commit 1): Pause, Resume and Paused on the
// Manager, and the promise that exporting them did not change what CreateSnapshot does.
//
// These tests drive the real HTTP path against a fake Firecracker over a Unix socket, the
// same way the rest of the package tests its API calls, so what is checked is the request
// a VM would actually receive — method, path and body — rather than a mock agreeing with
// itself.

// vmRecorder is a fake Firecracker that records the calls made to /vm and answers GET with
// whatever state it was told to report.
type vmRecorder struct {
	state string
	// calls are "METHOD /path state" for every request, in order.
	calls []string
}

func (v *vmRecorder) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := r.Method + " " + r.URL.Path
		if r.Method == http.MethodPatch {
			var body struct {
				State string `json:"state"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			entry += " " + body.State
			if body.State == "Paused" || body.State == "Resumed" {
				v.state = body.State
			}
		}
		v.calls = append(v.calls, entry)

		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"state": v.state, "vcpu_count": "1"})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

// TestPauseSendsThePausePatch is the exported Pause: one PATCH /vm carrying Paused.
func TestPauseSendsThePausePatch(t *testing.T) {
	vm := &vmRecorder{state: "Running"}
	socketPath, _ := startFakeFirecrackerAPI(t, vm.handler())

	m := &Manager{}
	require.NoError(t, m.Pause(context.Background(), socketPath))

	assert.Equal(t, []string{"PATCH /vm Paused"}, vm.calls, "exactly one request, and it is the pause")
}

// TestResumeSendsTheResumePatch is the exported Resume, and the property that matters for
// an idle policy: resuming a VM that is already running succeeds, so a caller unsure
// whether its pause landed can resume unconditionally.
func TestResumeSendsTheResumePatch(t *testing.T) {
	vm := &vmRecorder{state: "Paused"}
	socketPath, _ := startFakeFirecrackerAPI(t, vm.handler())

	m := &Manager{}
	require.NoError(t, m.Resume(context.Background(), socketPath))
	require.NoError(t, m.Resume(context.Background(), socketPath), "a second resume is harmless")

	assert.Equal(t, []string{"PATCH /vm Resumed", "PATCH /vm Resumed"}, vm.calls)
}

// TestPausedReadsTheInstanceState: Paused asks the VM rather than guessing, and maps the
// two states a pause policy cares about. "Not paused" is every other state Firecracker can
// report, including one this package has never seen.
func TestPausedReadsTheInstanceState(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{
		{"Paused", true},
		{"Running", false},
		{"something-newer-than-this-code", false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			vm := &vmRecorder{state: tc.state}
			socketPath, _ := startFakeFirecrackerAPI(t, vm.handler())

			m := &Manager{}
			got, err := m.Paused(context.Background(), socketPath)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, []string{"GET /vm"}, vm.calls, "the state is read, not written")
		})
	}
}

// TestPausedFailsWhenTheVMAnswersNoState is the refusal case: a VM that answers 200 with no
// state is not a VM this package can call running, and saying "not paused" would be a guess
// dressed as an answer.
func TestPausedFailsWhenTheVMAnswersNoState(t *testing.T) {
	socketPath, _ := startFakeFirecrackerAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"vcpu_count":"1"}`))
	}))

	m := &Manager{}
	_, err := m.Paused(context.Background(), socketPath)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no state")
}

// TestPausedReportsATransportFailure: a socket nobody answers on is an error, not a
// silently-running VM.
func TestPausedReportsATransportFailure(t *testing.T) {
	m := &Manager{}
	_, err := m.Paused(context.Background(), "/nonexistent/fc.sock")
	require.Error(t, err)
}

// TestCreateSnapshotStillPausesAndResumes keeps commit 1's promise: exporting Pause and
// Resume did not change CreateSnapshot, which must still pause the VM itself and wake it
// again afterwards. The test watches the wire, so it fails if the pause is ever dropped
// from the create path.
func TestCreateSnapshotStillPausesAndResumes(t *testing.T) {
	vm := &vmRecorder{state: "Running"}
	socketPath, _ := startFakeFirecrackerAPI(t, vm.handler())

	m := &Manager{config: SnapshotConfig{SnapshotDir: t.TempDir()}}
	// The create needs a place to put the images and a disk; what it does with them is
	// not the subject here, only that it pauses before the snapshot and resumes after.
	_, err := m.CreateSnapshot(context.Background(), "svc-1", socketPath, CreateOptions{})
	// An error is acceptable — a fake with no disk cannot produce a full snapshot — but
	// the pause must have been sent regardless, and the resume must follow the attempt.
	assert.Contains(t, vm.calls, "PATCH /vm Paused", "CreateSnapshot still pauses the VM")
	last := len(vm.calls) - 1
	if last >= 0 {
		assert.Equal(t, "PATCH /vm Resumed", vm.calls[last],
			"and it wakes the VM again, whatever the create did with the images")
	}
	_ = err
}
