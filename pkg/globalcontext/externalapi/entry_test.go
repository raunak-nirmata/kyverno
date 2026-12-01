package externalapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2beta1 "github.com/kyverno/kyverno/api/kyverno/v2beta1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	"github.com/kyverno/kyverno/pkg/event"
	"github.com/kyverno/kyverno/pkg/globalcontext/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// mockProjectionQuery is a Search-style projection test double
type mockProjectionQuery struct {
	result any
	err    error
}

func (m *mockProjectionQuery) Search(data any) (any, error) {
	return m.result, m.err
}

func TestEntry_Get_WithValidData(t *testing.T) {
	e := &entry{
		dataMap: map[string]any{
			"":            map[string]any{"key": "value"},
			"projection1": "projected-value",
		},
		err: nil,
	}

	tests := []struct {
		name       string
		projection string
		want       any
		wantErr    bool
	}{
		{
			name:       "get default projection",
			projection: "",
			want:       map[string]any{"key": "value"},
			wantErr:    false,
		},
		{
			name:       "get named projection",
			projection: "projection1",
			want:       "projected-value",
			wantErr:    false,
		},
		{
			name:       "get nonexistent projection",
			projection: "nonexistent",
			want:       nil,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := e.Get(tt.projection)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "no data available")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestEntry_Get_WithError(t *testing.T) {
	expectedErr := fmt.Errorf("api call failed")
	e := &entry{
		dataMap: map[string]any{},
		err:     expectedErr,
	}

	got, err := e.Get("")
	assert.Error(t, err)
	assert.Equal(t, expectedErr, err)
	assert.Nil(t, got)
}

func TestEntry_Get_WithNilData(t *testing.T) {
	e := &entry{
		dataMap: map[string]any{},
		err:     nil,
	}

	got, err := e.Get("projection")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no data available")
	assert.Nil(t, got)
}

func TestEntry_Get_WithPresentNilValue(t *testing.T) {
	// A projection evaluating to CEL null (or an empty optional) caches as a present
	// key with a nil value, which must be distinguishable from a missing key.
	e := &entry{
		dataMap: map[string]any{
			"projection1": nil,
		},
		err: nil,
	}

	got, err := e.Get("projection1")
	assert.NoError(t, err)
	assert.Nil(t, got)
}

func TestEntry_Get_EmptyProjectionName(t *testing.T) {
	e := &entry{
		dataMap: map[string]any{
			"": map[string]any{"data": "test"},
		},
		err: nil,
	}

	got, err := e.Get("")
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"data": "test"}, got)
}

func TestEntry_Stop_CallsStopFunction(t *testing.T) {
	stopCalled := false
	e := &entry{
		dataMap: make(map[string]any),
		stop: func() {
			stopCalled = true
		},
	}

	e.Stop()
	assert.True(t, stopCalled, "stop function should be called")
}

type blockingAPIClient struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingAPIClient) RawAbsPath(ctx context.Context, _ string, _ string, _ io.Reader) ([]byte, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestEntry_Stop_NoDeadlockWithInflightCall(t *testing.T) {
	client := &blockingAPIClient{started: make(chan struct{})}
	gce := &kyvernov2beta1.GlobalContextEntry{
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			APICall: &kyvernov2beta1.ExternalAPICall{
				APICall: kyverno.APICall{
					URLPath: "/apis",
					Method:  "GET",
				},
				RefreshInterval: &metav1.Duration{Duration: time.Millisecond},
				RetryLimit:      1,
			},
		},
	}

	e, err := New(
		context.Background(),
		gce,
		event.NewFake(),
		nil,
		nil,
		logr.Discard(),
		client,
		gce.Spec.APICall.APICall,
		gce.Spec.APICall.RefreshInterval.Duration,
		0,
		time.Second,
		false,
	)
	assert.NoError(t, err)

	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the API call to start")
	}

	done := make(chan struct{})
	go func() {
		e.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("entry.Stop() deadlocked while an API call was in flight")
	}
}

func TestEntry_Stop_WithNilStopFunction(t *testing.T) {
	e := &entry{
		dataMap: make(map[string]any),
		stop:    nil,
	}

	// Should panic when stop is nil
	assert.Panics(t, func() {
		e.Stop()
	}, "calling Stop with nil stop function should panic")
}

func TestEntry_SetData_WithValidJSON(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	jsonData := []byte(`{"name": "test", "value": 123}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err, "error should be nil after successful setData")
	assert.NotNil(t, e.dataMap[""], "default projection should be set")

	data := e.dataMap[""].(map[string]any)
	assert.Equal(t, "test", data["name"])
	assert.Equal(t, float64(123), data["value"]) // JSON numbers are float64
}

func TestEntry_SetData_WithInvalidJSON(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	invalidJSON := []byte(`{invalid json}`)
	e.setData(context.Background(), invalidJSON, nil)

	assert.Error(t, e.err, "error should be set for invalid JSON")
	assert.Contains(t, e.err.Error(), "invalid character")
}

func TestEntry_SetData_WithError(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	expectedErr := fmt.Errorf("api call error")
	e.setData(context.Background(), nil, expectedErr)

	assert.Equal(t, expectedErr, e.err, "error should be set")
}

func TestEntry_SetData_WithNonByteData(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	// Pass a string instead of []byte
	e.setData(context.Background(), "not a byte array", nil)

	assert.Error(t, e.err, "error should be set for non-byte data")
	assert.Contains(t, e.err.Error(), "data is not a byte array")
}

func TestEntry_SetData_WithProjections(t *testing.T) {
	mockQuery := &mockProjectionQuery{
		result: "projected-result",
		err:    nil,
	}

	e := &entry{
		dataMap: make(map[string]any),
		err:     nil,
		projections: []store.Projection{
			{
				Name:    "projection1",
				Program: queryProgram{query: mockQuery},
			},
		},
	}

	jsonData := []byte(`{"key": "value"}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err, "error should be nil")
	assert.NotNil(t, e.dataMap[""], "default projection should be set")
	assert.Equal(t, "projected-result", e.dataMap["projection1"], "named projection should be set")
}

func TestEntry_SetData_WithMultipleProjections(t *testing.T) {
	mockQuery1 := &mockProjectionQuery{
		result: "result1",
		err:    nil,
	}
	mockQuery2 := &mockProjectionQuery{
		result: "result2",
		err:    nil,
	}

	e := &entry{
		dataMap: make(map[string]any),
		err:     nil,
		projections: []store.Projection{
			{Name: "proj1", Program: queryProgram{query: mockQuery1}},
			{Name: "proj2", Program: queryProgram{query: mockQuery2}},
		},
	}

	jsonData := []byte(`{"data": "test"}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	assert.NotNil(t, e.dataMap[""])
	assert.Equal(t, "result1", e.dataMap["proj1"])
	assert.Equal(t, "result2", e.dataMap["proj2"])
}

func TestEntry_SetData_WithProjectionError(t *testing.T) {
	projectionErr := fmt.Errorf("projection query failed")
	mockQuery := &mockProjectionQuery{
		result: nil,
		err:    projectionErr,
	}

	e := &entry{
		dataMap: make(map[string]any),
		err:     nil,
		projections: []store.Projection{
			{
				Name:    "projection1",
				Program: queryProgram{query: mockQuery},
			},
		},
	}

	jsonData := []byte(`{"key": "value"}`)
	e.setData(context.Background(), jsonData, nil)

	assert.ErrorIs(t, e.err, projectionErr, "projection error should be set")
}

// TestEntry_SetData_WithCELExpressionProjection pins the apiCall shape: object is the
// parsed API response ({"items": [...]} for a list endpoint), so object.items.size() is
// the CEL equivalent of the entry's zero-projection read, and it yields an int64.
func TestEntry_SetData_WithCELExpressionProjection(t *testing.T) {
	prog, errs := compiler.CompileGlobalContextProjection(nil, "object.items.size()")
	require.Empty(t, errs)

	e := &entry{
		dataMap: make(map[string]any),
		projections: []store.Projection{
			{Name: "count", Program: prog},
		},
	}

	jsonData := []byte(`{"items": [1, 2, 3]}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	assert.Equal(t, int64(3), e.dataMap["count"])
	assert.IsType(t, int64(0), e.dataMap["count"])
}

// TestEntry_SetData_WithCELExpressionError exercises a CEL projection that fails to
// evaluate (reference to a field absent from the apiCall response); the eval error is
// surfaced as the entry error, naming the projection.
func TestEntry_SetData_WithCELExpressionError(t *testing.T) {
	prog, errs := compiler.CompileGlobalContextProjection(nil, "object.missingField.size()")
	require.Empty(t, errs)

	e := &entry{
		dataMap: make(map[string]any),
		projections: []store.Projection{
			{Name: "bad", Program: prog},
		},
	}

	jsonData := []byte(`{"items": [1, 2, 3]}`)
	e.setData(context.Background(), jsonData, nil)

	require.Error(t, e.err)
	// "bad" alone is the projection name; assert the eval failure is what surfaced.
	assert.Contains(t, e.err.Error(), "failed to apply projection \"bad\"")
}

// TestEntry_SetData_RequestBudgetExhaustion verifies, rather than assumes, the exhaustion
// behavior of the per-refresh-cycle requestbudget.EnsureBackground call wired into setData:
// a cheap projection and three near-per-program-limit CEL projections (each ~880,000 cost
// units, the same dual-charge shape as pkg/cel/compiler's nearLimitVariableExpr) consume
// EnsureBackground's 3,000,000 ceiling by the fourth, so the fifth (also near-limit) is
// refused by requestbudget.Exhausted before it runs at all. setData stops at the first
// projection error, so e.err is set for the whole cycle and dataMap is left untouched --
// not just the refused projection. The next cycle gets a fresh budget and recovers fully.
func TestEntry_SetData_RequestBudgetExhaustion(t *testing.T) {
	cheapQuery := &mockProjectionQuery{result: "cheap-ok"}

	// Same shape as pkg/cel/compiler's nearLimitVariableExpr: concatenating a dyn string
	// with itself costs ~880,000 at blobSize=2,200,000, just under the 1,000,000
	// per-program limit, so no single projection is refused by the program's own cost
	// limit -- only by the shared request budget accumulating across projections.
	const (
		costlyExpr    = `object.blob + object.blob`
		costlyBlobLen = 2_200_000
	)
	costlyProg, errs := compiler.CompileGlobalContextProjection(nil, costlyExpr)
	require.Empty(t, errs)

	blob := strings.Repeat("b", costlyBlobLen)
	jsonData, err := json.Marshal(map[string]any{"blob": blob})
	require.NoError(t, err)

	newEntry := func() *entry {
		return &entry{
			dataMap: map[string]any{
				"stale": "prior-cycle-value",
			},
			projections: []store.Projection{
				{Name: "cheap", Program: queryProgram{query: cheapQuery}},
				{Name: "costly1", Program: costlyProg},
				{Name: "costly2", Program: costlyProg},
				{Name: "costly3", Program: costlyProg},
				{Name: "costly4", Program: costlyProg},
			},
		}
	}

	e := newEntry()
	e.setData(context.Background(), jsonData, nil)

	require.Error(t, e.err, "the fourth costly projection must exhaust the 3,000,000 background budget")
	assert.True(t, errors.Is(e.err, requestbudget.ErrBudgetExceeded), "expected a requestbudget.ErrBudgetExceeded, got: %v", e.err)
	assert.Contains(t, e.err.Error(), `"costly4"`, "expected the fourth costly projection, not an earlier or later one, to be named as the one that tipped the budget over")
	assert.Equal(t, map[string]any{"stale": "prior-cycle-value"}, e.dataMap,
		"setData stops at the first error, so dataMap must be left exactly as it was before this cycle, not partially updated")

	// Recovery: the next refresh cycle gets a fresh budget (setData calls
	// requestbudget.EnsureBackground again on a ctx with no budget attached). The same
	// four-near-limit-projection workload against the same oversized blob would exhaust a
	// fresh 3,000,000 budget again every cycle -- that would be a correctly-enforced
	// ceiling, not a "recovery". To isolate the recovery behavior, the next cycle's data is
	// small (as a real apiCall response normally is; the prior response was the unusual,
	// oversized one), so every projection costs almost nothing and all five succeed.
	smallBlob := "small"
	smallJSON, err := json.Marshal(map[string]any{"blob": smallBlob})
	require.NoError(t, err)

	e.setData(context.Background(), smallJSON, nil)
	require.NoError(t, e.err, "the next cycle's fresh budget must admit all five projections once the workload is back under budget")
	for _, name := range []string{"costly1", "costly2", "costly3", "costly4"} {
		assert.Equal(t, smallBlob+smallBlob, e.dataMap[name], "projection %q should hold the concatenated blob after recovery", name)
	}
	assert.Equal(t, "cheap-ok", e.dataMap["cheap"])
}

// TestEntry_New_BadCELExpressionFails confirms a bad CEL expression fails New with an
// error naming the projection, before any apiCall worker starts.
func TestEntry_New_BadCELExpressionFails(t *testing.T) {
	gce := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gce"},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{
				{Name: "bad", Expression: "object.sizee()"},
			},
			APICall: &kyvernov2beta1.ExternalAPICall{},
		},
	}

	_, err := New(
		context.Background(),
		gce,
		event.NewFake(),
		nil,
		nil,
		logr.Discard(),
		nil,
		kyverno.APICall{},
		0,
		0,
		0,
		false,
	)

	require.Error(t, err)
	// "bad" alone is the projection name; assert the compile failure is what surfaced.
	assert.Contains(t, err.Error(), "failed to compile CEL expression for projection \"bad\"")
}

func TestEntry_SetData_EmptyJSON(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	jsonData := []byte(`{}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	assert.NotNil(t, e.dataMap[""])
	data := e.dataMap[""].(map[string]any)
	assert.Empty(t, data)
}

func TestEntry_SetData_JSONArray(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	jsonData := []byte(`[1, 2, 3]`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	assert.NotNil(t, e.dataMap[""])
	data := e.dataMap[""].([]any)
	assert.Len(t, data, 3)
	assert.Equal(t, float64(1), data[0])
}

func TestEntry_SetData_ComplexJSON(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	jsonData := []byte(`{
		"users": [
			{"name": "alice", "age": 30},
			{"name": "bob", "age": 25}
		],
		"metadata": {
			"count": 2,
			"version": "1.0"
		}
	}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	assert.NotNil(t, e.dataMap[""])

	data := e.dataMap[""].(map[string]any)
	users := data["users"].([]any)
	assert.Len(t, users, 2)

	metadata := data["metadata"].(map[string]any)
	assert.Equal(t, float64(2), metadata["count"])
	assert.Equal(t, "1.0", metadata["version"])
}

func TestEntry_SetData_NilByteArray(t *testing.T) {
	e := &entry{
		dataMap:     make(map[string]any),
		err:         nil,
		projections: []store.Projection{},
	}

	var nilBytes []byte
	e.setData(context.Background(), nilBytes, nil)

	assert.Error(t, e.err)
	assert.Contains(t, e.err.Error(), "unexpected end of JSON input")
}

func TestEntry_SetData_OverwritesPreviousData(t *testing.T) {
	e := &entry{
		dataMap: map[string]any{
			"": map[string]any{"old": "data"},
		},
		err:         nil,
		projections: []store.Projection{},
	}

	jsonData := []byte(`{"new": "data"}`)
	e.setData(context.Background(), jsonData, nil)

	assert.Nil(t, e.err)
	data := e.dataMap[""].(map[string]any)
	assert.Equal(t, "data", data["new"])
	assert.NotContains(t, data, "old")
}

func TestEntry_SetData_ClearsErrorOnSuccess(t *testing.T) {
	// Verify that a successful API call clears any previous error,
	// even when there are no projections configured.
	e := &entry{
		dataMap:     make(map[string]any),
		err:         fmt.Errorf("previous error"),
		projections: []store.Projection{},
	}

	jsonData := []byte(`{"key": "value"}`)
	e.setData(context.Background(), jsonData, nil)

	// After a successful call, the error must be cleared so that
	// Get() returns the fresh data instead of the stale error.
	assert.Nil(t, e.err, "error should be cleared after successful data fetch with no projections")
	assert.NotNil(t, e.dataMap[""], "data should be set after successful fetch")
}

func TestEntry_SetData_MultipleScenarios(t *testing.T) {
	tests := []struct {
		name        string
		data        any
		err         error
		projections []store.Projection
		wantErr     bool
		errContains string
	}{
		{
			name:        "valid json with no projections",
			data:        []byte(`{"test": "data"}`),
			err:         nil,
			projections: []store.Projection{},
			wantErr:     false,
		},
		{
			name:        "invalid json",
			data:        []byte(`{invalid}`),
			err:         nil,
			projections: []store.Projection{},
			wantErr:     true,
			errContains: "invalid character",
		},
		{
			name:        "error passed in",
			data:        nil,
			err:         fmt.Errorf("test error"),
			projections: []store.Projection{},
			wantErr:     true,
			errContains: "test error",
		},
		{
			name:        "non-byte data",
			data:        "string data",
			err:         nil,
			projections: []store.Projection{},
			wantErr:     true,
			errContains: "not a byte array",
		},
		{
			name: "projection error",
			data: []byte(`{"key": "value"}`),
			err:  nil,
			projections: []store.Projection{
				{
					Name: "test",
					Program: queryProgram{query: &mockProjectionQuery{
						result: nil,
						err:    fmt.Errorf("projection failed"),
					}},
				},
			},
			wantErr:     true,
			errContains: "projection failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &entry{
				dataMap:     make(map[string]any),
				err:         nil,
				projections: tt.projections,
			}

			e.setData(context.Background(), tt.data, tt.err)

			if tt.wantErr {
				assert.Error(t, e.err)
				if tt.errContains != "" {
					assert.Contains(t, e.err.Error(), tt.errContains)
				}
			} else {
				assert.Nil(t, e.err)
			}
		})
	}
}

// TestEntry_Stop_DoesNotHoldLockWhileWaitingForWorker is a regression test
// for the deadlock where Stop() held e.Lock() while waiting for the polling
// worker: a worker blocked in setData (which needs e.Lock()) could then never
// finish, so Stop's wait never returned. The channels below force exactly
// that interleaving deterministically: the worker only enters setData after
// Stop has begun waiting for it. With the old lock-holding Stop this test
// times out; with the fix it completes.
func TestEntry_Stop_DoesNotHoldLockWhileWaitingForWorker(t *testing.T) {
	workerReady := make(chan struct{})
	release := make(chan struct{})
	var worker sync.WaitGroup // stands in for the wait.Group in New

	e := &entry{dataMap: make(map[string]any)}
	worker.Add(1)
	e.stop = func() {
		// mirrors the production stop: signal the worker, then wait for it
		close(release)
		worker.Wait()
	}

	go func() {
		defer worker.Done()
		close(workerReady)
		<-release
		// needs e.Lock(); deadlocks if Stop still holds it while waiting
		e.setData(context.Background(), []byte(`{"key":"val"}`), nil)
	}()

	<-workerReady
	done := make(chan struct{})
	go func() {
		e.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop() deadlocked while a worker was calling setData")
	}

	// Stop is idempotent: a second call must not re-run the stop function
	// (which would panic closing the already-closed release channel).
	e.Stop()

	// the worker's setData must have completed and been applied
	e.Lock()
	defer e.Unlock()
	assert.Equal(t, map[string]any{"key": "val"}, e.dataMap[""])
}

func TestEntry_SetData_AtomicProjectionUpdates(t *testing.T) {
	// Independent snapshot of expected initial data map
	expectedSnapshot := map[string]any{
		"":               map[string]any{"key": "old"},
		"successfulProj": "old_val",
	}

	// Distinct map instance assigned to e.dataMap
	initialDataMap := map[string]any{
		"":               map[string]any{"key": "old"},
		"successfulProj": "old_val",
	}

	e := &entry{
		dataMap: initialDataMap,
		projections: []store.Projection{
			{
				Name: "successfulProj",
				Program: queryProgram{query: &mockProjectionQuery{
					result: "new_val",
					err:    nil,
				}},
			},
			{
				Name: "failingProj",
				Program: queryProgram{query: &mockProjectionQuery{
					err: fmt.Errorf("projection evaluation error"),
				}},
			},
		},
	}

	e.setData(context.Background(), []byte(`{"key":"new"}`), nil)

	assert.Error(t, e.err)
	assert.Contains(t, e.err.Error(), "projection evaluation error")
	assert.Equal(t, expectedSnapshot, e.dataMap)
}

// TestEntry_New_EmptyExpressionEmitsEvent pins the pruned-jmesPath guard: a projection with
// no expression fails New and emits one PolicyError event on the entry.
func TestEntry_New_EmptyExpressionEmitsEvent(t *testing.T) {
	gce := &kyvernov2beta1.GlobalContextEntry{
		ObjectMeta: metav1.ObjectMeta{Name: "test-gce"},
		Spec: kyvernov2beta1.GlobalContextEntrySpec{
			Projections: []kyvernov2beta1.GlobalContextEntryProjection{{Name: "count"}},
			APICall:     &kyvernov2beta1.ExternalAPICall{},
		},
	}
	recorder := &eventCollector{events: make(chan event.Info, 2)}

	_, err := New(context.Background(), gce, recorder, nil, nil, logr.Discard(), nil, kyverno.APICall{}, 0, 0, 0, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no expression")
	require.Len(t, recorder.events, 1)
	info := <-recorder.events
	assert.Equal(t, event.PolicyError, info.Reason)
	assert.Equal(t, "test-gce", info.Regarding.Name)
	// the fixture has empty TypeMeta, as lister objects do; kind and apiVersion must still be set
	assert.Equal(t, "GlobalContextEntry", info.Regarding.Kind)
	assert.Equal(t, "kyverno.io/v2beta1", info.Regarding.APIVersion)
}
