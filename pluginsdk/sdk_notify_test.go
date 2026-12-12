package pluginsdk

import (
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
