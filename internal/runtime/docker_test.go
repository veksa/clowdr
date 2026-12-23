package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemux(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(frame(1, "hel"))
	buf.Write(frame(2, "err1\n"))
	buf.Write(frame(1, "lo\nworld\npart"))
	var got []string
	err := Demux(&buf, func(stderr bool, line string) {
		if stderr {
			line = "E:" + line
		}
		got = append(got, line)
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != "E:err1|hello|world|part" {
		t.Fatal(got)
	}
}

func TestClientErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/nope/json"):
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(map[string]string{"message": "No such container: nope"})
		case strings.HasSuffix(r.URL.Path, "/info"):
			json.NewEncoder(w).Encode(map[string]any{
				"ServerVersion": "29.0.1",
				"DriverStatus":  [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}},
			})
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := d.ContainerInspect(ctx, "nope"); !errorsIsNotFound(err) {
		t.Fatalf("want not found, got %v", err)
	}
	if err := d.ContainerRemove(ctx, "nope2"); err == nil {
		t.Fatal("500 must be an error")
	}
	info, err := d.Info(ctx)
	if err != nil || !info.ContainerdStore() || info.ServerVersion != "29.0.1" {
		t.Fatal(info, err)
	}
}

func errorsIsNotFound(err error) bool {
	ae, ok := err.(*APIError)
	return ok && ae.Is(ErrNotFound) && strings.Contains(ae.Message, "No such container")
}

// A command that prints without end must not grow clowdrd's memory until the host kills it.
func TestExecOutputCapped(t *testing.T) {
	line := bytes.Repeat([]byte("y"), 32<<10-1)
	line = append(line, '\n')
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/c/exec"):
			json.NewEncoder(w).Encode(map[string]string{"Id": "e"})
		case strings.HasSuffix(r.URL.Path, "/exec/e/start"):
			for i := 0; i < 4*maxExecOutput/len(line); i++ {
				if _, err := w.Write(frame(1, string(line))); err != nil {
					return
				}
			}
		case strings.HasSuffix(r.URL.Path, "/exec/e/json"):
			json.NewEncoder(w).Encode(map[string]int{"ExitCode": 0})
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := d.Exec(context.Background(), "c", []string{"yes"})
	if err == nil {
		t.Fatal("an endless output must end in an error")
	}
	if len(out) > maxExecOutput {
		t.Fatalf("kept %d bytes of output, cap is %d", len(out), maxExecOutput)
	}
}

// The containers the client stops or removes are known as stopped on purpose while the call
// runs (docker's "die" can come before it returns) and for a while after; a start forgets it.
func TestStoppedOnPurpose(t *testing.T) {
	var d *Docker
	var during []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stop"), r.Method == "DELETE":
			during = append(during, d.StoppedOnPurpose("shop-api-r1-1"))
			w.WriteHeader(204)
		default:
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	var err error
	if d, err = New(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if d.StoppedOnPurpose("shop-api-r1-1") {
		t.Fatal("known before any stop")
	}
	if err := d.ContainerStop(ctx, "shop-api-r1-1", 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if !d.StoppedOnPurpose("0123abcd", "shop-api-r1-1") {
		t.Fatal("a stop is not known after the call returned")
	}
	if d.StoppedOnPurpose("shop-api-r2-1", "") {
		t.Fatal("another container is taken for the stopped one")
	}
	if err := d.ContainerStart(ctx, "shop-api-r1-1"); err != nil {
		t.Fatal(err)
	}
	if d.StoppedOnPurpose("shop-api-r1-1") {
		t.Fatal("a started container is still known as stopped: its crash would be missed")
	}
	if err := d.ContainerRemove(ctx, "shop-api-r1-1"); err != nil {
		t.Fatal(err)
	}
	if !d.StoppedOnPurpose("shop-api-r1-1") {
		t.Fatal("a removal is not known")
	}
	if len(during) != 2 || !during[0] || !during[1] {
		t.Fatalf("known during the calls: %v", during)
	}
	// Marks expire.
	d.stops.mark("old", -stopMarkTTL-time.Second)
	if d.StoppedOnPurpose("old") {
		t.Fatal("an expired mark still counts")
	}
}

func TestStats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{
			"cpu_stats": {"cpu_usage": {"total_usage": 1500}, "system_cpu_usage": 20000, "online_cpus": 2},
			"precpu_stats": {"cpu_usage": {"total_usage": 1000}, "system_cpu_usage": 10000},
			"memory_stats": {"usage": 300, "limit": 1000, "stats": {"inactive_file": 100}}
		}`))
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Stats(context.Background(), "c")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Stats{MemoryUsage: 200, MemoryLimit: 1000, CPUPercent: 10}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
