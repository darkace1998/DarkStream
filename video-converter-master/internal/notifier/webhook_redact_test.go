package notifier

import (
	"strings"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/models"
)

// Webhook URLs contain secrets; HTTP client errors quote the full URL.
func TestDeliveryErrorDoesNotContainURL(t *testing.T) {
	recorded := make(chan error, 1)
	wn := NewWebhookNotifier("http://127.0.0.1:1/hook?token=s3cret", []string{"failed"}, "",
		func(_, _ string, _, _ int, err error) { recorded <- err })
	defer wn.Shutdown(t.Context())
	wn.Notify("failed", &models.Job{ID: "j"})
	select {
	case err := <-recorded:
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("recorded error = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no delivery recorded")
	}
}
