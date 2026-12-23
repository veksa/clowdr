package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/veksa/clowdr/internal/ingress"
	"github.com/veksa/clowdr/internal/store"
)

// sleepy is a deployed service with sleep_after whose container is app, and the unix socket nginx
// passes its requests to.
type sleepy struct {
	*env
	sock string
	http *http.Client
}

func newSleepy(t *testing.T, app http.HandlerFunc) *sleepy {
	t.Helper()
	backend := httptest.NewServer(app)
	t.Cleanup(backend.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	e := newEnv(t)
	e.d.IP = host
	pc := e.projectClient(t, "shop", "example.com")
	push(t, pc, "shop/server:v1")
	s := svcSpec()
	s.Port, _ = strconv.Atoi(port)
	s.Domains = []string{"example.com"}
	s.SleepAfter = 15 * time.Minute
	if _, err := pc.Stream(context.Background(), "POST", Path("projects", "shop", "services", "server", "deploy"),
		DeployRequest{Spec: s, Tag: "v1"}, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "cs") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.api.Handler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return &sleepy{env: e, sock: sock, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableCompression: true,
	}}}
}

// sleep does what the engine does to an idle service.
func (s *sleepy) sleep(t *testing.T) {
	t.Helper()
	if err := s.st.SetAsleep("shop", "server", true); err != nil {
		t.Fatal(err)
	}
	for _, c := range s.d.RunningWith("shop-server-") {
		s.d.ContainerStop(context.Background(), c, 0)
	}
}

// request is one as nginx sends it.
func (s *sleepy) request(t *testing.T, method, path string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequest(method, "http://example.com"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set(ingress.ViaHeader, ingress.ViaServiceRoute)
	r.Header.Set(ingress.ServiceHeader, "shop/server")
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "example.com")
	return r
}

func (s *sleepy) do(t *testing.T, r *http.Request) (*http.Response, string) {
	t.Helper()
	resp, err := s.http.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestSleepingServiceWakesAndAnswers(t *testing.T) {
	var got *http.Request
	s := newSleepy(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-App", "yes")
		w.WriteHeader(http.StatusTeapot)
		w.Write(b)
	})
	s.sleep(t)
	// A path of the API and an escaped one: both belong to the service.
	r := s.request(t, "POST", "/v1/version/a%2Fb//c?q=1;2&s=secret", strings.NewReader("hello"))
	resp, body := s.do(t, r)
	if resp.StatusCode != http.StatusTeapot || body != "hello" || resp.Header.Get("X-App") != "yes" {
		t.Fatalf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
	if got.RequestURI != "/v1/version/a%2Fb//c?q=1;2&s=secret" || got.Host != "example.com" {
		t.Fatalf("%q %q", got.RequestURI, got.Host)
	}
	for h, want := range map[string]string{
		"X-Forwarded-For": "203.0.113.7", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "example.com",
		ingress.ViaHeader: "", ingress.ServiceHeader: "", "User-Agent": "Go-http-client/1.1",
	} {
		if g := strings.Join(got.Header.Values(h), ","); g != want {
			t.Errorf("%s: %q, want %q", h, g, want)
		}
	}
	if svc, _ := s.st.Service("shop", "server"); svc.Asleep || len(s.d.RunningWith("shop-server-")) != 1 {
		t.Fatalf("not awake: %+v", svc)
	}
	if strings.Contains(s.logs.String(), "secret") {
		t.Fatal("the query of the request got into the log")
	}
}

func TestSleepingServiceStatus(t *testing.T) {
	s := newSleepy(t, func(http.ResponseWriter, *http.Request) {})
	s.sleep(t)
	var st ServiceStatus
	if err := s.admin.Do(context.Background(), "GET", Path("projects", "shop", "services", "server"), nil, &st); err != nil {
		t.Fatal(err)
	}
	if !st.Sleeping || st.Stopped || len(st.Containers) != 1 || st.Containers[0].State != "sleeping" {
		t.Fatalf("%+v", st)
	}
}

func TestSleepingServiceUnavailable(t *testing.T) {
	s := newSleepy(t, func(http.ResponseWriter, *http.Request) {})
	unavailable := func(what string, r *http.Request) {
		t.Helper()
		resp, body := s.do(t, r)
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "Try again") {
			t.Fatalf("%s: %d %v %q", what, resp.StatusCode, resp.Header, body)
		}
		if strings.Contains(body, "shop") {
			t.Fatalf("%s: the visitor sees %q", what, body)
		}
	}
	s.sleep(t)
	img := "clowdr.local/shop/server:v1"
	s.d.Crash = map[string]bool{img: true}
	unavailable("wake fails", s.request(t, "GET", "/", nil))
	if !strings.Contains(s.logs.String(), "shop/server") {
		t.Fatalf("not logged:\n%s", s.logs)
	}
	r := s.request(t, "GET", "/", nil)
	r.Header.Set(ingress.ServiceHeader, "shop/other")
	unavailable("no such service", r)

	// Awake but nothing listens: not a 502 either.
	s.d.Crash = nil
	if err := s.st.SetAsleep("shop", "server", false); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close() // a port nobody listens on
	s.st.UpdateService("shop", "server", func(v *store.Service) error {
		v.Spec.Port = ln.Addr().(*net.TCPAddr).Port
		return nil
	})
	unavailable("connection refused", s.request(t, "GET", "/", nil))
}

func TestSleepingServiceWebSocket(t *testing.T) {
	s := newSleepy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			return
		}
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		for {
			l, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			fmt.Fprint(rw, "echo "+l)
			rw.Flush()
		}
	})
	s.sleep(t)
	c, err := net.Dial("unix", s.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: upgrade\r\nUpgrade: websocket\r\n%s: %s\r\n%s: shop/server\r\n\r\n",
		ingress.ViaHeader, ingress.ViaServiceRoute, ingress.ServiceHeader)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%+v %v", resp, err)
	}
	for i := range 3 {
		fmt.Fprintf(c, "m%d\n", i)
		if l, err := br.ReadString('\n'); err != nil || l != fmt.Sprintf("echo m%d\n", i) {
			t.Fatalf("%q %v", l, err)
		}
	}
}

// The headers count only when nginx sent them.
func TestServiceRouteHeadersFromOutside(t *testing.T) {
	s := newSleepy(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "the service") })
	r := s.request(t, "GET", "/", nil)
	u, _ := url.Parse(s.srv.URL)
	r.URL.Host = u.Host
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); strings.Contains(string(b), "the service") {
		t.Fatal("a request past nginx reached the service")
	}
}

func TestLongRequestNamesInTheJournalAreCut(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.com/"+strings.Repeat("a", 300)+"?token=x", nil)
	if c := cause(r); len(c) > 130 || strings.Contains(c, "token") || !strings.HasPrefix(c, "GET example.com/aaa") {
		t.Fatalf("%q", c)
	}
}
