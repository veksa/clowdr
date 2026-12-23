package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"github.com/veksa/clowdr/internal/ingress"
)

// sleepers passes on the requests nginx sends here for services that may sleep
// (spec.Service.SleepAfter), and wakes the service first if it does. It stands before everything
// else: such a request belongs to the service, whatever its path, and reaches no route of the API.
func (s *Server) sleepers(next http.Handler) http.Handler {
	tr := &http.Transport{
		DialContext:         s.Engine.DialContainer,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true, // the answer goes on as the service gave it
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project, service, ok := ingress.FromServiceRoute(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		unavailable := func(err error) {
			if r.Context().Err() != nil {
				return // the client went away
			}
			s.Log.Warn("service that may sleep did not take a request", "service", project+"/"+service, "err", err)
			w.Header().Set("Retry-After", "5")
			http.Error(w, ingress.NotAvailable, http.StatusServiceUnavailable)
		}
		target, done, err := s.Engine.Reach(r.Context(), project, service, cause(r))
		if err != nil {
			unavailable(err)
			return
		}
		defer done()
		rp := &httputil.ReverseProxy{
			Transport:     tr,
			FlushInterval: -1,
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL.Scheme, pr.Out.URL.Host = "http", target
				pr.Out.URL.RawQuery = pr.In.URL.RawQuery
				// nginx set these; the proxy drops them unless they are put back
				for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					if v := pr.In.Header.Values(h); len(v) > 0 {
						pr.Out.Header[h] = v
					}
				}
				pr.Out.Header.Del(ingress.ViaHeader)
				pr.Out.Header.Del(ingress.ServiceHeader)
			},
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				var op *net.OpError
				if errors.Is(err, context.Canceled) || (errors.As(err, &op) && op.Op == "dial") {
					unavailable(err)
					return
				}
				s.Log.Warn("service that may sleep broke off a request", "service", project+"/"+service, "err", err)
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		rp.ServeHTTP(w, r)
	})
}

// cause names the request that woke a service, without its query, which may hold secrets.
func cause(r *http.Request) string {
	path := strings.ToValidUTF8(r.URL.EscapedPath(), "")
	if len(path) > 100 {
		path = path[:100] + "…"
	}
	return r.Method + " " + r.Host + path
}
