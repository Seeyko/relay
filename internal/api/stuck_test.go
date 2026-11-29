package api_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Seeyko/relay/internal/core"
	"github.com/Seeyko/relay/internal/store"
)

// fakeTikTokInbox emulates the TikTok inbox upload: init, one chunk, status/fetch. status decides each
// status/fetch answer (the request is passed so it can hang until the client gives up).
type fakeTikTokInbox struct {
	mu     sync.Mutex
	inits  int
	puts   int
	status func(n int, w http.ResponseWriter, r *http.Request)
	polls  int
}

func (f *fakeTikTokInbox) server(t *testing.T) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		ok := func(data string) {
			io.WriteString(w, `{"data":`+data+`,"error":{"code":"ok","message":"","log_id":"x"}}`)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/user/info/":
			ok(`{"user":{"open_id":"oid","display_name":"Creator","username":"creator"}}`)
		case "POST /v2/post/publish/inbox/video/init/":
			f.inits++
			ok(`{"publish_id":"p_1","upload_url":"` + srv.URL + `/upload"}`)
		case "PUT /upload":
			f.puts++
			w.WriteHeader(201)
		case "POST /v2/post/publish/status/fetch/":
			f.polls++
			n := f.polls
			f.mu.Unlock()
			f.status(n, w, r)
			f.mu.Lock()
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func inboxPost(t *testing.T, e *env, base string) *store.Post {
	t.Helper()
	ctx := context.Background()
	acc, err := e.svc.ConnectAccount(ctx, "tiktok", "", map[string]string{"access_token": "AT", "base_url": base})
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.svc.SaveMedia(ctx, bytes.NewReader([]byte("0123456789")), "clip.mp4", "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := e.svc.Schedule(ctx, core.ScheduleInput{AccountIDs: []string{acc.ID}, Text: "clip", Media: []string{m.ID},
		Options: map[string]any{"posting_mode": "inbox"}})
	if err != nil {
		t.Fatal(err)
	}
	return ps[0]
}

// The feedback case: Relay stops (deploy) while TikTok is delivering an inbox upload. The post must not
// stay "publishing" with no error, and the retry must ask TikTok for the outcome instead of uploading the
// video a second time (the creator would get a duplicate in the inbox).
func TestInterruptedInboxPublishIsResumedNotReuploaded(t *testing.T) {
	e := newEnv(t)
	ctx, stop := context.WithCancel(context.Background())
	f := &fakeTikTokInbox{status: func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			stop() // SIGTERM while Relay waits for TikTok
			<-r.Context().Done()
			return
		}
		io.WriteString(w, `{"data":{"status":"SEND_TO_USER_INBOX"},"error":{"code":"ok","message":"","log_id":"x"}}`)
	}}
	p := inboxPost(t, e, f.server(t).URL)

	e.sched.RunDue(ctx)
	got, _ := e.svc.Store.GetPost(context.Background(), p.ID)
	if got.Status != store.StatusScheduled || got.RemoteID != "inbox:p_1" || got.Attempts != 1 || got.Error == "" {
		t.Fatalf("interrupted post must keep the publish id and be queued for a resume: %+v", got)
	}

	later := time.Now().Add(time.Hour).UTC()
	e.svc.Now = func() time.Time { return later }
	e.sched.RunDue(context.Background())
	got, _ = e.svc.Store.GetPost(context.Background(), p.ID)
	if got.Status != store.StatusPublished || got.RemoteID != "inbox:p_1" || len(got.RemoteIDs) != 1 {
		t.Fatalf("resumed post: %+v", got)
	}
	if f.inits != 1 || f.puts != 1 {
		t.Fatalf("video uploaded again on resume: %d inits, %d chunks", f.inits, f.puts)
	}
}

// A post left in "publishing" by a crash (nothing saved) is settled by the scheduler after StuckAfter:
// failed with a clear error when Relay does not know whether the network got it, resumed when the
// network id was saved.
func TestStuckPublishingIsSettled(t *testing.T) {
	e := newEnv(t)
	f := &fakeTikTokInbox{status: func(n int, w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":{"status":"SEND_TO_USER_INBOX"},"error":{"code":"ok","message":"","log_id":"x"}}`)
	}}
	base := f.server(t).URL
	ctx := context.Background()
	blind, sent := inboxPost(t, e, base), inboxPost(t, e, base)
	future := time.Now().Add(20 * time.Minute).UTC()
	for _, p := range []*store.Post{blind, sent} {
		p.Status, p.ScheduledAt = store.StatusPublishing, &future // not due before the sweep
		if p == sent {
			p.RemoteID = "inbox:p_1"
		}
		if err := e.svc.Store.UpdatePost(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	// Within StuckAfter: maybe still in flight, left alone.
	e.sched.RunDue(ctx)
	if got, _ := e.svc.Store.GetPost(ctx, blind.ID); got.Status != store.StatusPublishing {
		t.Fatalf("swept too early: %+v", got)
	}

	later := time.Now().Add(31 * time.Minute).UTC()
	e.svc.Now = func() time.Time { return later }
	e.sched.RunDue(ctx)
	got, _ := e.svc.Store.GetPost(ctx, blind.ID)
	if got.Status != store.StatusFailed || !strings.Contains(got.Error, "may have been delivered") {
		t.Fatalf("stuck post without network id: %+v", got)
	}
	got, _ = e.svc.Store.GetPost(ctx, sent.ID)
	if got.Status != store.StatusPublished || got.RemoteID != "inbox:p_1" {
		t.Fatalf("stuck post with network id: %+v", got)
	}
	if f.inits != 0 || f.puts != 0 {
		t.Fatalf("sweeper uploaded: %d inits, %d chunks", f.inits, f.puts)
	}
	// A manual retry of the failed post sends it again, as the user asked for it.
	if _, err := e.svc.PublishNow(ctx, blind.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.svc.Store.GetPost(ctx, blind.ID); got.Status != store.StatusPublished || f.inits != 1 {
		t.Fatalf("manual retry: %+v, %d inits", got, f.inits)
	}
}
