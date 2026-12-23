// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package mailyard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yousysadmin/mailyard/sdk/go/api"
)

// A REDIRECT IS AN ERROR, NOT A SEND. net/http follows the 301 behind a
// POST with a GET, and the list that came back decoded into an empty
// response with no error on it.
func TestARedirectedSendIsAnError(t *testing.T) {
	followed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			_, _ = w.Write([]byte(`{"emails":[]}`))

			return
		}

		http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
	}))
	defer srv.Close()

	own := &http.Client{}
	c := New(srv.URL, "myk_x", WithHTTPClient(own))

	_, err := c.Send(t.Context(), SendRequest{From: "a@x.test", To: []string{"b@x.test"}})
	if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusMovedPermanently {
		t.Errorf("a redirected send answered %v, want an Error with status 301", err)
	}

	_, err = c.API().ListTemplates(t.Context())
	if e, ok := errors.AsType[*api.Error](err); !ok || e.Status != http.StatusMovedPermanently {
		t.Errorf("a redirected call through API() answered %v, want an Error with status 301", err)
	}

	if followed {
		t.Error("the redirect was followed")
	}

	if own.CheckRedirect != nil {
		t.Error("the caller's own http.Client was changed")
	}
}
