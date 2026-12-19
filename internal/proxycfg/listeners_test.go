package proxycfg

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestListenerStatusRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listeners.json")
	if st, err := ReadListenerStatus(path); st != nil || err != nil {
		t.Fatalf("missing file: %v %v, want nil nil", st, err)
	}
	now := time.Now().Truncate(time.Second)
	err := WriteListenerStatus(path, ListenerStatus{UpdatedAt: now, PID: 7, Listeners: []ListenerState{
		{Addr: "10.0.0.1:40003", Service: "web"},
		{Addr: "10.0.0.1:40002", Service: "db", Ready: true, Backends: []string{"127.0.0.1:30000"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := ReadListenerStatus(path)
	if err != nil || st == nil {
		t.Fatalf("read: %v %v", st, err)
	}
	if len(st.Listeners) != 2 || st.Listeners[0].Addr != "10.0.0.1:40002" {
		t.Fatalf("listeners not sorted by address: %+v", st.Listeners)
	}
	if bad := st.NotReady(); len(bad) != 1 || bad[0].Service != "web" {
		t.Fatalf("NotReady = %+v", bad)
	}
	if st.Stale(now.Add(StatusStaleAfter - time.Second)) || !st.Stale(now.Add(StatusStaleAfter+time.Second)) {
		t.Error("staleness threshold wrong")
	}
	if StatusPath("/data/proxy/config.json") != "/data/proxy/listeners.json" || StatusPathFor("/data") != "/data/proxy/listeners.json" {
		t.Errorf("paths: %s %s", StatusPath("/data/proxy/config.json"), StatusPathFor("/data"))
	}
}

func TestReadListenerStatusRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listeners.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadListenerStatus(path); err == nil {
		t.Fatal("expected an error")
	}
}
