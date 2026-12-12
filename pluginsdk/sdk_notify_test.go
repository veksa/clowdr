package pluginsdk

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSentByCutsALongNotificationOnARune(t *testing.T) {
	n := Notification{Title: strings.Repeat("я", 150), Text: "x", Source: "clowdrd"}
	if err := n.SentBy("reports", time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if len(n.Title) > MaxNotifyTitle+len("…") || !strings.HasSuffix(n.Title, "я…") || n.Source != "reports" || n.Severity != "info" {
		t.Fatalf("%q %+v", n.Title, n)
	}
}

func TestListenAndServeRefusesUnknownArguments(t *testing.T) {
	args := os.Args
	defer func() { os.Args = args }()
	os.Args = []string{"plugin", "foo"}
	p := &Plugin{Name: "x", Version: "1"}
	if err := p.ListenAndServe(context.Background()); err == nil || !strings.Contains(err.Error(), "foo") {
		t.Fatalf("%v", err)
	}
	if PrintsManifest() {
		t.Fatal("foo is not manifest")
	}
}
