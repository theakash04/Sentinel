package ui

import (
	"os"
	"strings"
	"testing"
)

// The Worker must serve exactly the same page as the Go watchdog.
func TestWorkerModuleInSync(t *testing.T) {
	b, err := os.ReadFile("../worker/src/ui_html.ts")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != WorkerModule() {
		t.Fatal("watchdog/worker/src/ui_html.ts is stale: run `make ui`")
	}
}

// Data must never be rendered as HTML.
func TestNoInnerHTML(t *testing.T) {
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
		if strings.Contains(HTML, bad) {
			t.Errorf("index.html uses %s", bad)
		}
	}
	if !strings.Contains(HTML, `fetch(new URL("api/dashboard"`) {
		t.Error("page no longer fetches api/dashboard")
	}
}
