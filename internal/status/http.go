package status

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// pingEvery は変化がない間に SSE へコメント行を送る間隔。切れた接続に気づくため。
var pingEvery = 15 * time.Second

// writeTimeout は SSE の 1 回の書き込みにかけてよい時間。サーバーの WriteTimeout は接続全体の期限なので、書くたびに延ばす。
// 固まった相手がいても、停止のとき（main は 10 秒待つ）に間に合うよう短くする。
const writeTimeout = 5 * time.Second

// Register は mux に GET /status（JSON）と GET /status/events（SSE）を足す。
// 認証はない。private リポジトリの指摘が出るので、家のネットワークの外に出さない。
func (b *Board) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /status", b.serveJSON)
	mux.HandleFunc("GET /status/events", b.serveEvents)
}

func (b *Board) serveJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	s, _ := b.Snapshot()
	_ = json.NewEncoder(w).Encode(s)
}

// serveEvents はつないだ直後と変化のたびに、今の状態をまるごと送る。書いている間の変化は次の 1 回にまとまる。
// 相手が切れるか、サーバーが止まる（BaseContext が終わる）まで続ける。
func (b *Board) serveEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	send := func(format string, args ...any) bool {
		if err := rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		// select は終了と変化が同時なら変化を選ぶこともあるので、送る前に確かめる
		if r.Context().Err() != nil {
			return
		}
		s, changed := b.Snapshot()
		data, err := json.Marshal(s) // 改行は \n になるので 1 行に収まる
		if err != nil || !send("data: %s\n\n", data) {
			return
		}
		for waiting := true; waiting; {
			select {
			case <-r.Context().Done():
				return
			case <-ping.C:
				if !send(": ping\n\n") {
					return
				}
			case <-changed:
				waiting = false
			}
		}
	}
}
