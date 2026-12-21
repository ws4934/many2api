package emailprovider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"
)

func TestPrivateRequestError(t *testing.T) {
	for _, cause := range []error{errors.New("private-marker"), context.Canceled, context.DeadlineExceeded} {
		err := privateRequestError(&url.Error{Op: "Get", URL: "https://example.org/private-marker", Err: cause})
		if strings.Contains(err.Error(), "private-marker") || (cause == context.Canceled || cause == context.DeadlineExceeded) && !errors.Is(err, cause) {
			t.Fatal("mailbox transport error exposed a URL or lost cancellation")
		}
	}
}

func TestStrictGmailSkipsUnrelatedMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := path.Base(r.URL.Path)
		if id == "messages" {
			io.WriteString(w, `{"messages":[{"id":"order"},{"id":"other"},{"id":"old"},{"id":"match"}]}`)
			return
		}
		now := time.Now()
		from, to, subject := "Muse <noreply@muse.ai>", "target@gmail.com", "Your confirmation code is 654321"
		switch id {
		case "order":
			from = "shop@example.com"
			subject = "Order 123456 shipped"
		case "other":
			to = "another@gmail.com"
		case "old":
			now = now.Add(-time.Hour)
		}
		fmt.Fprintf(w, `{"internalDate":"%d","payload":{"headers":[{"name":"Subject","value":%q},{"name":"To","value":%q},{"name":"From","value":%q}]}}`, now.UnixMilli(), subject, to, from)
	}))
	defer server.Close()
	p, err := NewGmailProvider(Config{EmailCredential: "ya29.fixture", MuseOTP: true})
	if err != nil {
		t.Fatal(err)
	}
	p.(*GmailProvider).apiBase = server.URL
	code, msg, err := p.WaitOTP(t.Context(), "target@gmail.com", "", nil, time.Now().Add(-time.Second), time.Second, time.Millisecond, "", "")
	if err != nil || code != "654321" || msg["id"] != "match" {
		t.Fatal("picked unrelated message", err, msg["id"])
	}
}
