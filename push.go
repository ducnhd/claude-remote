package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// Web Push: the phone is told when a session needs the user or has
// finished, even with the page closed. On iPhone this needs the page added
// to the Home Screen (iOS 16.4+), which is what static/manifest.json and
// static/sw.js are for. Keys and subscriptions live in the data dir.

// pushSubscriber is the VAPID "sub" claim; push services want a URL or mailto.
const pushSubscriber = "https://github.com/ducnhd/claude-remote"

type Pusher struct {
	mu   sync.Mutex
	dir  string
	keys struct {
		Public  string `json:"public"`
		Private string `json:"private"`
	}
	subs []webpush.Subscription
	// send is swapped out in tests.
	send func(msg []byte, sub *webpush.Subscription, o *webpush.Options) (*http.Response, error)
	// last throttles per tag, so a chatty session cannot buzz the phone.
	last map[string]time.Time
}

func NewPusher(dataDir string) *Pusher {
	p := &Pusher{dir: dataDir, send: webpush.SendNotification, last: map[string]time.Time{}}
	if b, err := os.ReadFile(filepath.Join(dataDir, "vapid.json")); err == nil {
		json.Unmarshal(b, &p.keys)
	}
	if p.keys.Public == "" {
		priv, pub, err := webpush.GenerateVAPIDKeys()
		if err != nil {
			log.Printf("push: VAPID keys: %v", err)
		} else {
			p.keys.Private, p.keys.Public = priv, pub
			b, _ := json.Marshal(p.keys)
			os.WriteFile(filepath.Join(dataDir, "vapid.json"), b, 0o600)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dataDir, "push.json")); err == nil {
		json.Unmarshal(b, &p.subs)
	}
	return p
}

func (p *Pusher) saveLocked() {
	b, _ := json.Marshal(p.subs)
	if err := os.WriteFile(filepath.Join(p.dir, "push.json"), b, 0o600); err != nil {
		log.Printf("push: %v", err)
	}
}

func (p *Pusher) Subscribe(sub webpush.Subscription) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, s := range p.subs {
		if s.Endpoint == sub.Endpoint {
			p.subs[i] = sub
			p.saveLocked()
			return
		}
	}
	p.subs = append(p.subs, sub)
	p.saveLocked()
}

func (p *Pusher) Unsubscribe(endpoint string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.subs[:0]
	for _, s := range p.subs {
		if s.Endpoint != endpoint {
			out = append(out, s)
		}
	}
	p.subs = out
	p.saveLocked()
}

func (p *Pusher) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs)
}

type pushMessage struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag"`
}

// Notify sends to every subscribed device, in the background. A device the
// push service no longer knows (404/410) is dropped. Repeats of the same
// tag within minGap are skipped.
func (p *Pusher) Notify(m pushMessage, minGap time.Duration) {
	p.mu.Lock()
	if minGap > 0 && time.Since(p.last[m.Tag]) < minGap {
		p.mu.Unlock()
		return
	}
	p.last[m.Tag] = time.Now()
	subs := append([]webpush.Subscription(nil), p.subs...)
	opts := &webpush.Options{
		Subscriber: pushSubscriber, VAPIDPublicKey: p.keys.Public, VAPIDPrivateKey: p.keys.Private,
		TTL: 3600, Urgency: webpush.UrgencyHigh, Topic: "",
	}
	send := p.send
	p.mu.Unlock()
	if len(subs) == 0 || opts.VAPIDPrivateKey == "" {
		return
	}
	data, _ := json.Marshal(m)
	go func() {
		for i := range subs {
			resp, err := send(data, &subs[i], opts)
			if err != nil {
				log.Printf("push: %v", err)
				continue
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
				p.Unsubscribe(subs[i].Endpoint)
			case resp.StatusCode >= 300:
				log.Printf("push: %s answered %d", hostOf(subs[i].Endpoint), resp.StatusCode)
			}
		}
	}()
}

func hostOf(u string) string {
	if pu, err := url.Parse(u); err == nil {
		return pu.Host
	}
	return "?"
}

// notifySession is the workspace's notify hook.
func (s *Server) notifySession(ls *LiveSession, state string) {
	info := ls.info()
	title := "✅ " + info.Name + " finished"
	if state == stateWaiting {
		title = "⏳ " + info.Name + " needs you"
	}
	body := info.Message
	if body == "" {
		body = info.Agent + " · " + shortPath(info.Dir)
	}
	s.push.Notify(pushMessage{Title: title, Body: body, URL: "/?session=" + url.QueryEscape(info.ID), Tag: info.ID + state}, 15*time.Second)
}

func shortPath(p string) string {
	return filepath.Base(filepath.Dir(p)) + "/" + filepath.Base(p)
}

func (s *Server) handlePushKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"key": s.push.keys.Public, "devices": s.push.Count()})
}

// pushServiceHosts are the browsers' Web Push services (Chrome/Android,
// Firefox, Safari/iOS, Edge). Anything else would make the server POST to an
// arbitrary host, including ones on the Mac's own network.
var pushServiceHosts = []string{"fcm.googleapis.com", "push.services.mozilla.com", "push.apple.com", "notify.windows.com"}

func pushServiceHost(host string) bool {
	host = strings.ToLower(host)
	for _, h := range pushServiceHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var sub webpush.Subscription
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&sub); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid subscription")
		return
	}
	// The server will POST to this URL: only ever an HTTPS push service.
	u, err := url.Parse(sub.Endpoint)
	if err != nil || u.Scheme != "https" || !pushServiceHost(u.Hostname()) || sub.Keys.P256dh == "" || sub.Keys.Auth == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid subscription")
		return
	}
	s.push.Subscribe(sub)
	log.Printf("push: device subscribed (%s)", u.Host)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req)
	s.push.Unsubscribe(req.Endpoint)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if !jsonPost(w, r) {
		return
	}
	s.push.Notify(pushMessage{Title: "🔔 claude-remote", Body: "Notifications work.", URL: "/", Tag: "test"}, 0)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "devices": s.push.Count()})
}
