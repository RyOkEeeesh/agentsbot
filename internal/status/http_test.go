package status

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, b *Board, config func(*http.Server)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	b.Register(mux)
	srv := httptest.NewUnstartedServer(mux)
	if config != nil {
		config(srv.Config)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// events は SSE をつなぎ、届いた行（空行を除く）を返す channel を返す。切れたら channel が閉じる。
func events(t *testing.T, url string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/status/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	lines := make(chan string, 1000)
	go func() {
		defer close(lines)
		defer res.Body.Close()
		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}
	}()
	return lines
}

func next(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		if !ok {
			t.Fatal("stream closed")
		}
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return ""
}

func decode(t *testing.T, line string) Snapshot {
	t.Helper()
	data, ok := strings.CutPrefix(line, "data: ")
	var s Snapshot
	if err := json.Unmarshal([]byte(data), &s); !ok || err != nil {
		t.Fatalf("line = %q, err = %v", line, err)
	}
	return s
}

func TestStatusJSON(t *testing.T) {
	mux := http.NewServeMux()
	New("fixbot", 1).Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/status", nil))
	if ct := w.Header().Get("Content-Type"); w.Code != 200 || ct != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("code = %d, header = %v", w.Code, w.Header())
	}
	for _, want := range []string{`"bot":"fixbot"`, `"running":[]`, `"waiting":[]`, `"recent":[]`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("body lacks %s: %s", want, w.Body)
		}
	}
}

// サーバーの WriteTimeout を過ぎても切れず、改行や HTML を含む題名も 1 つのイベントで届く。
func TestEvents(t *testing.T) {
	b, q := start(t, 1)
	srv := serve(t, b, func(s *http.Server) { s.WriteTimeout = 100 * time.Millisecond })
	lines := events(t, srv.URL)
	if s := decode(t, next(t, lines)); s.Bot != "reviewbot" || len(s.Running) != 0 {
		t.Errorf("first = %+v", s)
	}
	time.Sleep(300 * time.Millisecond)

	release := make(chan struct{})
	defer close(release)
	const title = "<b>a\nb</b>"
	submit(b, q, pr(1, title), hold(release))
	for {
		if s := decode(t, next(t, lines)); len(s.Running) == 1 {
			if s.Running[0].Title != title {
				t.Errorf("title = %q", s.Running[0].Title)
			}
			return
		}
	}
}

func TestEventsPing(t *testing.T) {
	old := pingEvery
	pingEvery = 10 * time.Millisecond
	b := New("reviewbot", 1)
	srv := serve(t, b, nil)
	t.Cleanup(func() {
		srv.Close() // 接続が終わってから戻す
		pingEvery = old
	})
	lines := events(t, srv.URL)
	next(t, lines)
	if l := next(t, lines); l != ": ping" {
		t.Errorf("line = %q", l)
	}
}

// 画面を開いたままでも、bot の停止は待たされない。
func TestEventsStopsWithServer(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	srv := serve(t, New("reviewbot", 1), func(s *http.Server) {
		s.BaseContext = func(net.Listener) context.Context { return ctx }
	})
	next(t, events(t, srv.URL))
	stop()
	sctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := srv.Config.Shutdown(sctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// 読まない相手がつないだままでも、ジョブは進む。
func TestEventsSlowClientDoesNotBlockJobs(t *testing.T) {
	b, q := start(t, 1)
	srv := serve(t, b, nil)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /status/events HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 100_000) // 受け側のバッファを埋める
	for i := range int64(100) {
		submit(b, q, pr(i, long), func(ctx context.Context) {
			Update(ctx, func(j *Job) { j.Result = &Result{Kind: ResultApproved, Comments: int(j.Number)} })
		})
	}
	waitUntil(t, b, func(s Snapshot) bool { return len(s.Recent) == 50 && s.Recent[0].Result.Comments == 99 })
}
