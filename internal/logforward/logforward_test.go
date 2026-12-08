package logforward

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestLokiSend(t *testing.T) {
	var path string
	var got struct{ Streams []lokiStream }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	l, err := NewLoki(srv.URL+"/", Auth{})
	if err != nil {
		t.Fatal(err)
	}
	a, b := map[string]string{"workload": "a"}, map[string]string{"workload": "b"}
	err = l.Send(context.Background(), []Entry{
		{Labels: a, Time: time.Unix(0, 1), Line: "one"},
		{Labels: b, Time: time.Unix(0, 2), Line: "two"},
		{Labels: a, Time: time.Unix(0, 3), Line: "three"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/loki/api/v1/push" {
		t.Errorf("path = %q", path)
	}
	if len(got.Streams) != 2 || len(got.Streams[0].Values) != 2 || got.Streams[0].Values[1] != [2]string{"3", "three"} {
		t.Errorf("streams = %+v", got.Streams)
	}
}

func TestLokiErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad labels", http.StatusBadRequest)
	}))
	defer srv.Close()
	l, _ := NewLoki(srv.URL, Auth{})
	var se *StatusError
	if err := l.Send(context.Background(), []Entry{{Line: "x"}}); !errors.As(err, &se) || !se.Permanent() {
		t.Errorf("err = %v, want permanent StatusError", err)
	}
	if (&StatusError{Code: http.StatusTooManyRequests}).Permanent() {
		t.Error("429 must be retried")
	}
	if _, err := NewLoki("loki:3100", Auth{}); err == nil {
		t.Error("URL without scheme accepted")
	}
}

func TestForwarderDropsOldest(t *testing.T) {
	f := New(nil)
	for i := range bufferSize + 3 {
		f.Add(Entry{Line: strconv.Itoa(i)})
	}
	if f.Dropped() != 3 {
		t.Errorf("dropped = %d", f.Dropped())
	}
	if first := f.take()[0].Line; first != "3" {
		t.Errorf("oldest = %q", first)
	}
}

type flakySink struct {
	calls int
	got   chan []Entry
}

func (s *flakySink) Send(_ context.Context, b []Entry) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("down")
	}
	s.got <- b
	return nil
}

func TestForwarderRetries(t *testing.T) {
	s := &flakySink{got: make(chan []Entry, 1)}
	f := New(s)
	f.Add(Entry{Line: "keep"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)
	select {
	case b := <-s.got:
		if len(b) != 1 || b[0].Line != "keep" {
			t.Errorf("batch = %+v", b)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("batch never redelivered")
	}
}

func TestLineWriter(t *testing.T) {
	var got []Entry
	w := &lineWriter{add: func(e Entry) { got = append(got, e) }}
	_, _ = io.WriteString(w, "2026-01-02T03:04:05.5Z hel")
	_, _ = io.WriteString(w, "lo world\nlevel=fatal msg=nope\n")
	if len(got) != 1 || got[0].Line != "hello world" {
		t.Fatalf("entries = %+v", got)
	}
	want := time.Date(2026, 1, 2, 3, 4, 5, 5e8, time.UTC)
	if !got[0].Time.Equal(want) || !w.last.Equal(want) {
		t.Errorf("time = %v, last = %v", got[0].Time, w.last)
	}
}
