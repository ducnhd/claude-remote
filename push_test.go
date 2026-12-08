package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

const validSub = `{"endpoint":"https://web.push.apple.com/abc","keys":{"p256dh":"BNcR","auth":"tB"}}`

func TestPushSubscribeValidates(t *testing.T) {
	s, jwt := videoTestServer(t)
	for body, want := range map[string]int{
		validSub: 200,
		`{"endpoint":"http://169.254.169.254/x","keys":{"p256dh":"a","auth":"b"}}`:             400,
		`{"endpoint":"https://push.example/x"}`:                                                400,
		`{"endpoint":"https://192.168.1.10/x","keys":{"p256dh":"a","auth":"b"}}`:               400,
		`{"endpoint":"https://evilpush.apple.com.example/x","keys":{"p256dh":"a","auth":"b"}}`: 400,
	} {
		if w := postJSON(s, jwt, "/api/push/subscribe", json.RawMessage(body)); w.Code != want {
			t.Errorf("%s: want %d, got %d", body, want, w.Code)
		}
	}
	if s.push.Count() != 1 {
		t.Fatalf("devices %d", s.push.Count())
	}
	if NewPusher(s.config.DataDir).Count() != 1 {
		t.Error("subscriptions not persisted")
	}
	if NewPusher(s.config.DataDir).keys.Public != s.push.keys.Public {
		t.Error("VAPID keys must be stable across restarts")
	}
}

func TestPushNotifyDropsGoneDevices(t *testing.T) {
	p := NewPusher(t.TempDir())
	var sub webpush.Subscription
	json.Unmarshal([]byte(validSub), &sub)
	p.Subscribe(sub)
	var mu sync.Mutex
	var got []pushMessage
	status := http.StatusCreated
	p.send = func(msg []byte, _ *webpush.Subscription, o *webpush.Options) (*http.Response, error) {
		if o.VAPIDPrivateKey == "" || o.Subscriber == "" {
			t.Error("VAPID not set")
		}
		var m pushMessage
		json.Unmarshal(msg, &m)
		mu.Lock()
		got = append(got, m)
		code := status
		mu.Unlock()
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	wait := func(n int) {
		for i := 0; i < 100; i++ {
			mu.Lock()
			l := len(got)
			mu.Unlock()
			if l >= n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("expected %d sends", n)
	}
	p.Notify(pushMessage{Title: "a", Tag: "s1waiting"}, time.Minute)
	wait(1)
	p.Notify(pushMessage{Title: "again", Tag: "s1waiting"}, time.Minute) // throttled
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(got) != 1 || got[0].Title != "a" {
		t.Fatalf("throttle: %+v", got)
	}
	status = http.StatusGone
	mu.Unlock()
	p.Notify(pushMessage{Title: "b", Tag: "other"}, time.Minute)
	wait(2)
	for i := 0; i < 100 && p.Count() != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if p.Count() != 0 {
		t.Fatal("a device the push service calls gone must be dropped")
	}
}

func TestPushTestNeedsAuth(t *testing.T) {
	s, _ := videoTestServer(t)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, offerRequest("/api/push/test", `{}`, "http://example.com", "", "application/json"))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", w.Code)
	}
}
