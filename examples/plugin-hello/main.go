// A minimal server plugin (docs/plugin-host.md): GET /hello on its public routes, POST /notes
// on its project routes, which it keeps per project in its data volume, drops when the project
// goes, and announces through the notification bus to whatever plugin delivers notifications.
//
//	CGO_ENABLED=0 go build -o hello ./examples/plugin-hello
//	mkdir data && touch data/.keep   # the image's /data, owned by its user, gives the volume its owner
//	printf 'FROM scratch\nCOPY hello /hello\nCOPY --chown=65534:65534 data /data\nUSER 65534:65534\nENTRYPOINT ["/hello"]\n' >Dockerfile
//	docker build -t hello-plugin .
//	clowctl plugin install hello --push hello-plugin --grant http:public,http:project,events:projects,notify:send --memory 16m
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/veksa/clowdr/pluginsdk"
)

func main() {
	host := &pluginsdk.Host{}
	public := http.NewServeMux()
	public.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello %s at %s\n", pluginsdk.Project(r), pluginsdk.BaseURL(r))
	})
	project := http.NewServeMux()
	project.HandleFunc("POST /notes", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if err == nil {
			err = os.WriteFile(notes(pluginsdk.Project(r)), b, 0o600)
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// a notification is a hint: the note is kept whether or not one is delivered
		if err := host.Notify(r.Context(), pluginsdk.Notification{Project: pluginsdk.Project(r), Kind: "note", Title: "a new note", Text: string(b)}); err != nil {
			log.Print(err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	project.HandleFunc("GET /notes", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, notes(pluginsdk.Project(r)))
	})
	p := &pluginsdk.Plugin{Name: "hello", Version: "1.0.0", Description: "an example", Public: public, Project: project, Sends: true,
		Events: func(_ context.Context, e pluginsdk.Event) error {
			switch e.Kind {
			case pluginsdk.EventProjectRemoved:
				return drop(e.Project)
			case pluginsdk.EventProjectRenamed:
				if err := os.Rename(notes(e.Project), notes(e.To)); err != nil && !os.IsNotExist(err) {
					return err
				}
			case pluginsdk.EventProjects:
				files, _ := filepath.Glob(filepath.Join(pluginsdk.DataDir(), "*.notes"))
				for _, f := range files {
					if name := filepath.Base(f[:len(f)-len(".notes")]); !slices.Contains(e.Projects, name) {
						drop(name)
					}
				}
			}
			return nil
		}}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := p.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}

func notes(project string) string { return filepath.Join(pluginsdk.DataDir(), project+".notes") }

func drop(project string) error {
	if err := os.Remove(notes(project)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
