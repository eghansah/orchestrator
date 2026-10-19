package raft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/eghansah/orchestrator/pkg/types"
)

func seedWorkload(t *testing.T, f *fsm) {
	t.Helper()
	wl := types.Workload{
		ID:   "w1",
		Kind: types.KindContainer,
		Container: &types.ContainerSpec{
			Image:  "nginx",
			Env:    []string{"A=1"},
			Labels: map[string]string{"tier": "front"},
			Ports:  []types.PortMapping{{ContainerPort: 80, Protocol: "tcp"}},
		},
	}
	if res := applyCmd(t, f, cmdApplyWorkload, wl); res != nil {
		t.Fatalf("apply workload: %v", res)
	}
	if res := applyCmd(t, f, cmdRegisterNode, types.Node{ID: "n1", TLSCert: []byte{1, 2, 3}}); res != nil {
		t.Fatalf("register node: %v", res)
	}
}

func TestStateSnapshotUnchangedByLaterCommands(t *testing.T) {
	f := newFSM()
	seedWorkload(t, f)
	snap := f.State()

	updated := snap.Clone().Workloads["w1"]
	updated.Container.Image = "nginx:2"
	if res := applyCmd(t, f, cmdApplyWorkload, updated); res != nil {
		t.Fatalf("update workload: %v", res)
	}
	if res := applyCmd(t, f, cmdApplyWorkload, types.Workload{ID: "w2", Kind: types.KindContainer, Container: &types.ContainerSpec{Image: "redis"}}); res != nil {
		t.Fatalf("apply w2: %v", res)
	}
	if res := applyCmd(t, f, cmdRemoveWorkload, "w1"); res != nil {
		t.Fatalf("remove w1: %v", res)
	}

	if got := snap.Workloads["w1"].Container.Image; got != "nginx" {
		t.Errorf("snapshot workload image = %q after later commands, want nginx", got)
	}
	if _, ok := snap.Workloads["w2"]; ok {
		t.Error("snapshot gained a workload applied after it was taken")
	}
}

func TestStateSnapshotMutationDoesNotReachFSM(t *testing.T) {
	f := newFSM()
	seedWorkload(t, f)
	snap := f.State()

	// Top-level maps.
	snap.Workloads["intruder"] = types.Workload{ID: "intruder"}
	delete(snap.Nodes, "n1")
	// Nested pointers, slices, maps and byte slices.
	wl := snap.Workloads["w1"]
	wl.Container.Image = "evil"
	wl.Container.Env[0] = "A=evil"
	wl.Container.Labels["tier"] = "evil"
	wl.PortAllocations[0].AllocatedPort = 1

	fresh := f.Clone()
	if _, ok := fresh.Workloads["intruder"]; ok {
		t.Error("map insert into snapshot reached the FSM")
	}
	if _, ok := fresh.Nodes["n1"]; !ok {
		t.Error("map delete on snapshot reached the FSM")
	}
	c := fresh.Workloads["w1"].Container
	if c.Image != "nginx" || c.Env[0] != "A=1" || c.Labels["tier"] != "front" {
		t.Errorf("nested snapshot mutation reached the FSM: %+v", c)
	}
	if fresh.Workloads["w1"].PortAllocations[0].AllocatedPort == 1 {
		t.Error("port allocation mutation reached the FSM")
	}
}

// Clone exposes the FSM's private state for assertions, bypassing the cache.
func (f *fsm) Clone() ClusterState {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return deepCopy(f.state)
}

// TestClusterStateDeepCopyable fills every exported field reachable from
// ClusterState and checks the copy shares no maps, slices or pointers with the
// original. A field type deepCopy cannot isolate (interface, func, chan) fails
// the test, so new fields cannot silently become shared.
func TestClusterStateDeepCopyable(t *testing.T) {
	var orig ClusterState
	fill(t, reflect.ValueOf(&orig).Elem(), "ClusterState", 0)
	cp := deepCopy(orig)
	if !reflect.DeepEqual(orig, cp) {
		t.Fatal("deep copy is not equal to the original")
	}
	assertDisjoint(t, reflect.ValueOf(orig), reflect.ValueOf(cp), "ClusterState")
}

func fill(t *testing.T, v reflect.Value, path string, depth int) {
	t.Helper()
	if depth > 12 {
		t.Fatalf("%s: type nesting too deep (recursive type?)", path)
	}
	switch v.Kind() {
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		fill(t, k, path+"[key]", depth+1)
		e := reflect.New(v.Type().Elem()).Elem()
		fill(t, e, path+"[]", depth+1)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fill(t, s.Index(0), path+"[0]", depth+1)
		v.Set(s)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		fill(t, p.Elem(), path+"*", depth+1)
		v.Set(p)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Unix(1700000000, 0)))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fill(t, v.Field(i), path+"."+v.Type().Field(i).Name, depth+1)
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fill(t, v.Index(i), fmt.Sprintf("%s[%d]", path, i), depth+1)
		}
	case reflect.Interface, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		t.Errorf("%s: %s field cannot be deep-copied; deepCopy would share it", path, v.Kind())
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	}
}

func assertDisjoint(t *testing.T, a, b reflect.Value, path string) {
	t.Helper()
	switch a.Kind() {
	case reflect.Map:
		if a.Len() > 0 && a.UnsafePointer() == b.UnsafePointer() {
			t.Errorf("%s: map shared between original and copy", path)
		}
		iter := a.MapRange()
		for iter.Next() {
			assertDisjoint(t, iter.Value(), b.MapIndex(iter.Key()), path+"[]")
		}
	case reflect.Slice:
		if a.Len() > 0 && a.UnsafePointer() == b.UnsafePointer() {
			t.Errorf("%s: slice backing array shared between original and copy", path)
		}
		for i := 0; i < a.Len(); i++ {
			assertDisjoint(t, a.Index(i), b.Index(i), path+"[i]")
		}
	case reflect.Pointer:
		if !a.IsNil() && a.Pointer() == b.Pointer() {
			t.Errorf("%s: pointer shared between original and copy", path)
		}
		if !a.IsNil() {
			assertDisjoint(t, a.Elem(), b.Elem(), path+"*")
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if a.Type().Field(i).IsExported() {
				assertDisjoint(t, a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)
			}
		}
	}
}

func TestStateConcurrentApplyAndRead(t *testing.T) {
	f := newFSM()
	seedWorkload(t, f)
	var wg sync.WaitGroup
	var reads atomic.Int64
	stop := make(chan struct{})
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ; ; reads.Add(1) {
				select {
				case <-stop:
					return
				default:
				}
				s := f.State()
				for _, wl := range s.Workloads {
					if wl.Container != nil {
						_ = len(wl.Container.Env) + len(wl.Container.Labels) + len(wl.PortAllocations)
					}
				}
				_ = len(s.Nodes)
			}
		}()
	}
	// Keep applying until readers have overlapped with plenty of writes.
	for i := 0; i < 200 || reads.Load() < 1000; i++ {
		wl := types.Workload{ID: fmt.Sprintf("w%d", i%10), Kind: types.KindContainer,
			Container: &types.ContainerSpec{Image: "img", Env: []string{"I=" + fmt.Sprint(i)}, Labels: map[string]string{"i": fmt.Sprint(i)},
				Ports: []types.PortMapping{{ContainerPort: 80}}}}
		if res := applyCmd(t, f, cmdApplyWorkload, wl); res != nil {
			t.Fatalf("apply: %v", res)
		}
		if i%7 == 0 {
			applyCmd(t, f, cmdRemoveWorkload, wl.ID)
		}
	}
	close(stop)
	wg.Wait()
}

type bufSink struct {
	bytes.Buffer
}

func (s *bufSink) ID() string    { return "test" }
func (s *bufSink) Cancel() error { return nil }
func (s *bufSink) Close() error  { return nil }

func TestSnapshotRestoreRoundTrip(t *testing.T) {
	f := newFSM()
	seedWorkload(t, f)
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var sink bufSink
	if err := snap.Persist(&sink); err != nil {
		t.Fatalf("persist: %v", err)
	}

	g := newFSM()
	_ = g.State() // populate the cache so Restore must invalidate it
	if err := g.Restore(io.NopCloser(&sink)); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !reflect.DeepEqual(f.State(), g.State()) {
		t.Fatal("restored state differs from the original")
	}
}

// TestRestoreOlderSnapshot restores state persisted before newer maps
// (cron, config values, trusted CAs, ...) existed, then applies commands that
// use them.
func TestRestoreOlderSnapshot(t *testing.T) {
	old := map[string]any{
		"workloads": map[string]any{"w1": map[string]any{"ID": "w1", "Container": map[string]any{"Name": "web", "Image": "nginx"}}},
		"nodes":     map[string]any{"n1": map[string]any{"ID": "n1"}},
		"next_port": portPoolStart,
	}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	f := newFSM()
	if err := f.Restore(io.NopCloser(bytes.NewReader(data))); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if f.State().Workloads["w1"].Name() != "web" {
		t.Fatal("older snapshot workload not restored")
	}
	at := time.Unix(1700000000, 0).UTC()
	if res := applyCmd(t, f, cmdApplyCronJob, types.CronJobSpec{ID: "j1", Name: "job"}); res != nil {
		t.Fatalf("cron job after old restore: %v", res)
	}
	if res := applyCmd(t, f, cmdClaimCronFiring, types.CronFiring{ID: "f1", JobID: "j1", ScheduledAt: at}); res != nil {
		t.Fatalf("cron claim after old restore: %v", res)
	}
	if _, ok := f.State().CronFirings["f1"]; !ok {
		t.Fatal("cron firing missing after old restore")
	}
}

var _ raft.SnapshotSink = (*bufSink)(nil)
