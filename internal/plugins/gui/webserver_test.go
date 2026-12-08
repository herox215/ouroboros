package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ouroboros/internal/config"
	"ouroboros/internal/home"
	"ouroboros/internal/web"
	"ouroboros/plugin"
)

// pageFor returns a page of the thread in a home dir that is enabled for the
// user "owner" with the password "correct horse battery", its server, and the
// dir of the profile.
func pageFor(t *testing.T) (*http.Client, *httptest.Server, home.Dir) {
	t.Helper()
	return pageOf(t, fakeProfile("pythia"))
}

// pageOf is pageFor with the profile p behind the page.
func pageOf(t *testing.T, p *profile) (*http.Client, *httptest.Server, home.Dir) {
	t.Helper()
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(string(dir), config.Config{Model: "m",
		Web: config.Web{Enabled: true, User: "owner", Password: hash}}); err != nil {
		t.Fatal(err)
	}
	front := newWebFront(dir, p)
	server := httptest.NewServer(front.handler)
	t.Cleanup(server.Close)
	return stillClient(), server, dir
}

// stillClient is a client that does not follow the redirect of a login, so
// that the cookie it sets can be read from the response itself.
func stillClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// signIn posts the form and returns the response.
func signIn(t *testing.T, client *http.Client, base, user, password string) *http.Response {
	t.Helper()
	res, err := client.PostForm(base+"/login", url.Values{"user": {user}, "password": {password}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// session is the cookie of the login in res.
func sessionOf(t *testing.T, res *http.Response) *http.Cookie {
	t.Helper()
	for _, cookie := range res.Cookies() {
		if cookie.Name == sessionCookie {
			return cookie
		}
	}
	return nil
}

// do makes a request with the session of a login, if there is one.
func do(t *testing.T, client *http.Client, method, raw string, cookie *http.Cookie, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The pictures the thread shows are the owner's: the page serves them only
// with the session of a login, and nothing else of the profile.
func TestPicturesAreServedBehindTheLogin(t *testing.T) {
	client, server, dir := pageFor(t)
	name, _, err := pictures{dir: dir.Pictures()}.keep(picture(t))
	if err != nil {
		t.Fatal(err)
	}
	res := do(t, client, http.MethodGet, server.URL+mediaPath+name, nil, nil)
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("a picture without a login: %d", res.StatusCode)
	}
	res.Body.Close()
	login := signIn(t, client, server.URL, "owner", "correct horse battery")
	cookie := sessionOf(t, login)
	login.Body.Close()
	res = do(t, client, http.MethodGet, server.URL+mediaPath+name, cookie, nil)
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("a picture with a login: %d, %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if got := len(body(t, res)); got != len(picture(t)) {
		t.Fatalf("served %d bytes", got)
	}
	res = do(t, client, http.MethodGet, server.URL+mediaPath+"nothing.png", cookie, nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("a picture that is none: %d", res.StatusCode)
	}
	res.Body.Close()
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A page that nobody is signed in to sends the browser to the login, and its
// API answers no browser at all.
func TestPageNeedsALogin(t *testing.T) {
	client, server, _ := pageFor(t)
	// The files of the page are the same code for everyone, and the worker
	// of a phone cannot cache them through a redirect.
	if res, err := client.Get(server.URL + "/app.js"); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("app.js: %v, %v", res.StatusCode, err)
	}
	if res := do(t, client, "GET", server.URL+"/", nil, nil); res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login" {
		t.Fatalf("the page without a login answers %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res := do(t, client, "GET", server.URL+"/login", nil, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("the login form answers %d", res.StatusCode)
	} else if text := body(t, res); !strings.Contains(text, `rel="manifest"`) {
		// A phone installs the app from the page it is on, and a browser
		// without a session sees only this one.
		t.Fatalf("the login form does not let a phone install the app: %q", text)
	}
	res := do(t, client, "GET", server.URL+"/api/initial", nil, nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the API without a login answers %d", res.StatusCode)
	}
	if text := body(t, res); !strings.Contains(text, "signed out") {
		t.Fatalf("the API says %q", text)
	}
}

// The login asks for what the configuration keeps, and lets the browser in
// with a cookie only when both are right.
func TestLoginAndCookie(t *testing.T) {
	client, server, _ := pageFor(t)
	res := signIn(t, client, server.URL, "owner", "wrong password")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong password is answered %d", res.StatusCode)
	}
	if text := body(t, res); !strings.Contains(text, "Wrong user or password") {
		t.Fatalf("the form does not say what was wrong: %q", text)
	}
	if cookie := sessionOf(t, res); cookie != nil {
		t.Fatal("a wrong password got a session")
	}

	res = signIn(t, client, server.URL, "owner", "correct horse battery")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("the right password is answered %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	cookie := sessionOf(t, res)
	if cookie == nil || !cookie.HttpOnly || cookie.Value == "" {
		t.Fatalf("no session cookie, or one a script reads: %v", res.Header.Values("Set-Cookie"))
	}

	page := do(t, client, "GET", server.URL+"/", cookie, nil)
	text := body(t, page)
	if page.StatusCode != http.StatusOK || !strings.Contains(text, "./shim.js") || !strings.Contains(text, "./app.js") {
		t.Fatalf("the page is answered %d: %q", page.StatusCode, text)
	}
	initial := do(t, client, "GET", server.URL+"/api/initial", cookie, nil)
	if state := body(t, initial); !strings.Contains(state, `"profile":"pythia"`) || !strings.Contains(state, `"thread":"owner/`) {
		t.Fatalf("the page is told %q", state)
	}
}

// A change has to come from the page itself: the header is what a form of
// another site cannot set.
func TestSendNeedsThePage(t *testing.T) {
	client, server, _ := pageFor(t)
	res := signIn(t, client, server.URL, "owner", "correct horse battery")
	cookie := sessionOf(t, res)
	if cookie == nil {
		t.Fatalf("no session: %d", res.StatusCode)
	}
	post := do(t, client, "POST", server.URL+"/api/send", cookie, nil)
	if post.StatusCode != http.StatusForbidden {
		t.Fatalf("a message without the header is answered %d", post.StatusCode)
	}
	post.Body.Close()
}

// An event of the stream is dropped by EventSource when it has no data line at
// all: the two that say everything with their name need an empty one.
func TestStreamEventsCarryData(t *testing.T) {
	var out strings.Builder
	if err := writeEvent(&out, sseEvent{event: "ended"}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "data:") || !strings.Contains(got, "event: ended") {
		t.Fatalf("an event without a body is written as %q", got)
	}
	out.Reset()
	if err := writeEvent(&out, sseEvent{event: "events", data: []byte("[]")}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "data: []") {
		t.Fatalf("the body of an event is written as %q", got)
	}
}

// A tab names itself, so that two tabs of one browser do not share one
// history cursor: the header names it on the requests of the app, the query on
// the stream, and a request that names no tab gets a window of its own.
func TestEachTabNamesItself(t *testing.T) {
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	tab := func(request *http.Request) *webClient {
		t.Helper()
		return front.client(httptest.NewRecorder(), request)
	}
	named := func(path, id string, header bool) *webClient {
		t.Helper()
		request := httptest.NewRequest("GET", path, nil)
		if header {
			request.Header.Set(clientHeader, id)
		}
		client := tab(request)
		if client == nil {
			t.Fatalf("no window for %q", path)
		}
		return client
	}
	first, second := strings.Repeat("a", 43), strings.Repeat("b", 43)
	if client := named("/api/initial", first, true); client.id != first {
		t.Fatalf("the header named the tab %q", client.id)
	}
	if client := named("/api/events?client="+second, "", false); client.id != second {
		t.Fatalf("the query named the tab %q", client.id)
	}
	if front.clients.size() != 2 {
		t.Fatalf("two tabs share a window: %d windows", front.clients.size())
	}
	// The same tab says the same name again, and keeps its window.
	if client := named("/api/history?before=1", first, true); client.id != first {
		t.Fatalf("the first tab is now %q", client.id)
	}
	if front.clients.size() != 2 {
		t.Fatalf("a tab got a second window: %d", front.clients.size())
	}
	// A request that says nothing is named here, and told so in a cookie.
	request := httptest.NewRequest("GET", "/api/initial", nil)
	recorder := httptest.NewRecorder()
	if client := front.client(recorder, request); client == nil || !validClientID(client.id) {
		t.Fatalf("a request without a name got %v", client)
	} else if cookie := recorder.Result().Cookies(); len(cookie) != 1 || cookie[0].Name != clientCookie {
		t.Fatalf("a request without a name is told no name: %v", recorder.Header())
	}
}

// A tab with a stream open is not idle, however quiet the thread is: reaping
// it would take the window its stream is on away.
func TestReapSparesATabWithAStream(t *testing.T) {
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	request := httptest.NewRequest("GET", "/api/initial", nil)
	request.Header.Set(clientHeader, strings.Repeat("a", 43))
	client := front.client(httptest.NewRecorder(), request)
	stream, cancel := client.subscribe()
	defer cancel()
	client.mu.Lock()
	client.last = time.Now().Add(-3 * webIdle)
	client.mu.Unlock()
	front.clients.reap(webIdle)
	if front.clients.size() != 1 {
		t.Fatal("a tab with a stream open was reaped")
	}
	cancel()
	// The idle time counts from when the stream ended.
	front.clients.reap(webIdle)
	if front.clients.size() != 1 {
		t.Fatal("a tab whose stream just ended was reaped")
	}
	client.mu.Lock()
	client.last = time.Now().Add(-3 * webIdle)
	client.mu.Unlock()
	front.clients.reap(webIdle)
	if front.clients.size() != 0 {
		t.Fatal("a tab that said nothing for hours is kept")
	}
	if _, ok := <-stream; ok {
		t.Fatal("the stream of a tab that is let go is still open")
	}
}

// Closing the page ends the streams of the browsers on it: a stream that stays
// open keeps its request, and the goroutine that reads it, for good.
func TestCloseEndsTheStreams(t *testing.T) {
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	request := httptest.NewRequest("GET", "/api/initial", nil)
	request.Header.Set(clientHeader, strings.Repeat("a", 43))
	client := front.client(httptest.NewRecorder(), request)
	stream, cancel := client.subscribe()
	defer cancel()
	front.clients.closeAll()
	if _, ok := <-stream; ok {
		t.Fatal("the stream of a closed page is still open")
	}
	if front.clients.size() != 0 {
		t.Fatalf("%d windows are left after closing the page", front.clients.size())
	}
}

// What the thread told while no stream was open is in the snapshot of an Open,
// and is dropped with it: a stream that replayed it would show it twice.
func TestForgetDropsTheQueue(t *testing.T) {
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	request := httptest.NewRequest("GET", "/api/initial", nil)
	request.Header.Set(clientHeader, strings.Repeat("a", 43))
	client := front.client(httptest.NewRecorder(), request)
	client.broadcast(sseEvent{event: "events", data: []byte("[]")})
	client.forget()
	stream, cancel := client.subscribe()
	defer cancel()
	select {
	case message := <-stream:
		t.Fatalf("an event the snapshot holds came again: %+v", message)
	default:
	}
}

// The caller of a login is the address it came from, also behind the proxy of
// the tailnet, where every request comes from the host itself.
func TestCallerKeyNamesTheCaller(t *testing.T) {
	named := func(remote string, forwarded ...string) (string, string) {
		t.Helper()
		request := httptest.NewRequest("POST", "/login", nil)
		request.RemoteAddr = remote
		for _, line := range forwarded {
			request.Header.Add("X-Forwarded-For", line)
		}
		caller, key := callerKey(request, "owner")
		if caller != "" && key != caller+"|owner" {
			t.Fatalf("the key %q is not the caller %q and the name", key, caller)
		}
		return caller, key
	}
	// A request of the host that names no caller is everyone behind the
	// proxy: it has no address of its own to count, only the name.
	if got, key := named("127.0.0.1:1234"); got != "" || key != "127.0.0.1|owner" {
		t.Fatalf("a caller of the host is named %q, with the key %q", got, key)
	}
	// A proxy that adds a line of its own puts it after the caller's.
	if got, _ := named("127.0.0.1:1234", "203.0.113.9", "100.64.0.7"); got != "100.64.0.7" {
		t.Fatalf("a forwarded line the caller wrote is used: %q", got)
	}
	// An address with a port is still the address.
	if got, _ := named("127.0.0.1:1234", "100.64.0.7:41000"); got != "100.64.0.7" {
		t.Fatalf("a forwarded address with a port is named %q", got)
	}
	// What the proxy appends is what it saw, and the last entry is its own.
	if got, _ := named("127.0.0.1:1234", "100.64.0.7"); got != "100.64.0.7" {
		t.Fatalf("a caller behind the proxy is named %q", got)
	}
	// A caller can write the entries before the one the proxy appended, to
	// pass for another address or to hold the owner up. It is not believed.
	if got, _ := named("127.0.0.1:1234", "203.0.113.9, 100.64.0.7"); got != "100.64.0.7" {
		t.Fatalf("a forwarded entry the caller wrote is used: %q", got)
	}
	if got, _ := named("127.0.0.1:1234", "not an address"); got != "" {
		t.Fatalf("what is no address is taken for one: %q", got)
	}
	// What a request from the network says about its caller is not believed
	// either: it would let one address pass for another, and block it.
	if got, _ := named("100.64.0.9:5555", "203.0.113.9"); got != "100.64.0.9" {
		t.Fatalf("a caller of the network is named %q", got)
	}
}

// A spray of names from one address is held up as an address, and not only as
// a name: otherwise every name starts a count of its own and the node hashes
// for as long as the spray lasts.
func TestLoginHoldsUpAnAddressWhateverNameItTries(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(string(dir), config.Config{Model: "m",
		Web: config.Web{Enabled: true, User: "owner", Password: hash}}); err != nil {
		t.Fatal(err)
	}
	front := newWebFront(dir, fakeProfile("pythia"))
	front.callers = web.NewThrottle(2, time.Minute, time.Hour)
	// As behind the proxy of the tailnet, which says whom it came for.
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Forwarded-For", "100.64.0.7")
		front.handler.ServeHTTP(rw, r)
	}))
	defer server.Close()
	client := stillClient()
	for _, user := range []string{"owner", "nobody", "anyone"} {
		res := signIn(t, client, server.URL, user, "wrong password")
		res.Body.Close()
	}
	res := signIn(t, client, server.URL, "owner", "correct horse battery")
	defer res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a spray of names is answered %d, not held up", res.StatusCode)
	}
}

// A tab that was reloaded leaves its window behind with no stream on it. What
// the thread tells does not keep that window: only the browser does.
func TestReapTakesAWindowTheThreadAloneKeeps(t *testing.T) {
	front := newWebFront(home.Dir(t.TempDir()), fakeProfile("pythia"))
	request := httptest.NewRequest("GET", "/api/initial", nil)
	request.Header.Set(clientHeader, strings.Repeat("b", 43))
	client := front.client(httptest.NewRecorder(), request)
	client.mu.Lock()
	client.last = time.Now().Add(-2 * webIdle)
	client.mu.Unlock()
	client.broadcast(sseEvent{event: "events", data: []byte("[]")})
	front.clients.reap(webIdle)
	client.mu.Lock()
	closed := client.closed
	client.mu.Unlock()
	if !closed {
		t.Fatal("a window nobody looks at is kept because the thread spoke")
	}
}

// Behind a proxy that names no caller, every caller shares the address of the
// host: a spray of names from one of them must not hold the owner up.
func TestLoginOfTheHostWithoutAnAddressCountsOnlyTheName(t *testing.T) {
	request := httptest.NewRequest("POST", "/login", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	caller, _ := callerKey(request, "x")
	if caller != "" {
		t.Fatalf("the host is counted as a caller: %q", caller)
	}
	var none *web.Throttle
	if _, ok := none.Start("anything"); !ok {
		t.Fatal("no count held an attempt up")
	}
	none.Cancel("anything")
	none.Failed("anything")
	none.Cleared("anything")
}

// The page asks which build the node serves: the window keeps the name it came
// with, and another name after a restart is another build, which the page
// loads itself anew. The name needs no login: it says nothing of the owner.
func TestAssetsNameTheBuildOfThePage(t *testing.T) {
	client, server, _ := pageFor(t)
	res := do(t, client, http.MethodGet, server.URL+"/assets", nil, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the build of the page without a login: %d", res.StatusCode)
	}
	var answer struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if answer.Version == "" {
		t.Fatal("the page names no build")
	}
	if answer.Version != assetVersion() {
		t.Fatalf("the page names %q, its files are %q", answer.Version, assetVersion())
	}
	// The same files name the same build, however often they are asked.
	res = do(t, client, http.MethodGet, server.URL+"/assets", nil, nil)
	var again struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(res.Body).Decode(&again); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if again.Version != answer.Version {
		t.Fatalf("the build of the page changed by itself: %q, then %q", answer.Version, again.Version)
	}
}

func TestLoginEdgeCasesLogoutAndCallerWithoutPort(t *testing.T) {
	dir := home.Dir(t.TempDir())
	hash, err := web.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(string(dir), config.Config{Model: "m",
		Web: config.Web{Enabled: true, User: "owner", Password: hash}}); err != nil {
		t.Fatal(err)
	}
	front := newWebFront(dir, fakeProfile("pythia"))
	front.throttle = web.NewThrottle(1, time.Minute, time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Forwarded-For", "100.64.0.8")
		front.handler.ServeHTTP(rw, r)
	}))
	t.Cleanup(server.Close)
	client := stillClient()

	// Malformed form body returns 400.
	badReq, err := http.NewRequest(http.MethodPost, server.URL+"/login", strings.NewReader("user=%ZZ"))
	if err != nil {
		t.Fatal(err)
	}
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRes, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if badRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed login form = %d, want 400", badRes.StatusCode)
	}

	// Per-user throttle blocks before per-address callers throttle and cancels callers reservation.
	r1 := signIn(t, client, server.URL, "owner", "wrong")
	r1.Body.Close()
	r2 := signIn(t, client, server.URL, "owner", "correct horse battery")
	r2.Body.Close()
	if r2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("per-user throttle status = %d, want 429", r2.StatusCode)
	}
	front.throttle = web.NewThrottle(5, time.Minute, time.Hour)

	// Session issue failure returns 500.
	oldIssue := issueSession
	t.Cleanup(func() { issueSession = oldIssue })
	issueSession = func(*web.Sessions) (string, error) { return "", errors.New("rng down") }
	rIssue := signIn(t, client, server.URL, "owner", "correct horse battery")
	if rIssue.StatusCode != http.StatusInternalServerError || !strings.Contains(body(t, rIssue), "session cannot be started") {
		t.Fatalf("issue failure = %d", rIssue.StatusCode)
	}
	issueSession = oldIssue

	// Normal login, then GET /login while signed in redirects to /, then POST /logout revokes session.
	okRes := signIn(t, client, server.URL, "owner", "correct horse battery")
	cookie := sessionOf(t, okRes)
	okRes.Body.Close()
	if cookie == nil {
		t.Fatal("missing session cookie")
	}

	loginAgain := do(t, client, http.MethodGet, server.URL+"/login", cookie, nil)
	loginAgain.Body.Close()
	if loginAgain.StatusCode != http.StatusSeeOther || loginAgain.Header.Get("Location") != "/" {
		t.Fatalf("GET /login while signed in = %d -> %q", loginAgain.StatusCode, loginAgain.Header.Get("Location"))
	}

	outRes := do(t, client, http.MethodPost, server.URL+"/logout", cookie, nil)
	outRes.Body.Close()
	if outRes.StatusCode != http.StatusSeeOther || outRes.Header.Get("Location") != "/login" {
		t.Fatalf("POST /logout = %d -> %q", outRes.StatusCode, outRes.Header.Get("Location"))
	}
	afterLogout := do(t, client, http.MethodGet, server.URL+"/api/initial", cookie, nil)
	afterLogout.Body.Close()
	if afterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked cookie still valid: %d", afterLogout.StatusCode)
	}

	// Broken configuration during login cancels throttle reservations and returns 500.
	if err := os.WriteFile(filepath.Join(string(dir), "config.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	rCfg := signIn(t, client, server.URL, "owner", "correct horse battery")
	if rCfg.StatusCode != http.StatusInternalServerError || !strings.Contains(body(t, rCfg), "cannot read its configuration") {
		t.Fatalf("broken config login = %d", rCfg.StatusCode)
	}

	// callerAddress handles RemoteAddr without a port.
	noPortReq := httptest.NewRequest(http.MethodPost, "/login", nil)
	noPortReq.RemoteAddr = "100.64.0.9"
	if caller, key := callerKey(noPortReq, "owner"); caller != "100.64.0.9" || key != "100.64.0.9|owner" {
		t.Fatalf("callerKey without port = %q, %q", caller, key)
	}
}

func TestWebAPIEndpointsAndClientFailures(t *testing.T) {
	s := &fakeSessions{
		past: []plugin.SessionEvent{{Kind: plugin.SessionMessage, Text: "hi", At: time.Unix(100, 0)}},
		list: []plugin.SessionInfo{{ID: "abc", Title: "Work"}},
	}
	p := fakeProfile("pythia")
	p.sessions = s
	client, server, _ := pageOf(t, p)

	login := signIn(t, client, server.URL, "owner", "correct horse battery")
	cookie := sessionOf(t, login)
	login.Body.Close()

	// Client ID validation rejects 43-char ID with non-URL-safe rune, and falls back to clientCookie.
	if validClientID(strings.Repeat("a", 42) + "!") {
		t.Fatal("validClientID accepted '!'")
	}
	validID := strings.Repeat("c", 43)
	reqWithClientCookie, err := http.NewRequest(http.MethodGet, server.URL+"/api/initial", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqWithClientCookie.AddCookie(cookie)
	reqWithClientCookie.AddCookie(&http.Cookie{Name: clientCookie, Value: validID})
	resCookie, err := client.Do(reqWithClientCookie)
	if err != nil {
		t.Fatal(err)
	}
	resCookie.Body.Close()
	if resCookie.StatusCode != http.StatusOK {
		t.Fatalf("initial with client cookie = %d", resCookie.StatusCode)
	}

	// Token generation failure makes w.client return nil across all tab-scoped endpoints.
	oldToken := newClientToken
	t.Cleanup(func() { newClientToken = oldToken })
	newClientToken = func() (string, error) { return "", errors.New("no token") }
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/initial"},
		{http.MethodPost, "/api/open"},
		{http.MethodGet, "/api/history?before=0"},
		{http.MethodGet, "/api/sessions"},
		{http.MethodGet, "/api/session?id=abc"},
		{http.MethodPost, "/api/send"},
		{http.MethodPost, "/api/stop"},
		{http.MethodGet, "/api/events"},
	} {
		res := do(t, client, tc.method, server.URL+tc.path, cookie, nil)
		res.Body.Close()
		if res.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s %s with broken token = %d, want 500", tc.method, tc.path, res.StatusCode)
		}
	}
	newClientToken = oldToken

	tabHeaders := map[string]string{clientHeader: validID, webHeader: "1"}
	doBody := func(method, path, payload string, hdr map[string]string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if payload != "" {
			rdr = strings.NewReader(payload)
		}
		req, err := http.NewRequest(method, server.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(cookie)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// /api/open error then success.
	s.watchErr = errors.New("watch down")
	res := doBody(http.MethodPost, "/api/open", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("open error = %d, want 409", res.StatusCode)
	}
	s.watchErr = nil
	res = doBody(http.MethodPost, "/api/open", "", tabHeaders)
	if res.StatusCode != http.StatusOK || !strings.Contains(body(t, res), `"hi"`) {
		t.Fatalf("open success = %d", res.StatusCode)
	}

	// /api/history: invalid number, invalid cursor, then valid cursor.
	res = doBody(http.MethodGet, "/api/history?before=abc", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("history bad number = %d, want 400", res.StatusCode)
	}
	res = doBody(http.MethodGet, "/api/history?before=99", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("history bad cursor = %d, want 409", res.StatusCode)
	}
	res = doBody(http.MethodGet, "/api/history?before=0", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("history ok = %d, want 200", res.StatusCode)
	}

	// /api/sessions: error then success.
	s.listErr = errors.New("list down")
	res = doBody(http.MethodGet, "/api/sessions", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("sessions error = %d, want 409", res.StatusCode)
	}
	s.listErr = nil
	res = doBody(http.MethodGet, "/api/sessions", "", tabHeaders)
	if res.StatusCode != http.StatusOK || !strings.Contains(body(t, res), `"Work"`) {
		t.Fatalf("sessions ok = %d", res.StatusCode)
	}

	// /api/session: error then success.
	s.watchErr = errors.New("watch down")
	res = doBody(http.MethodGet, "/api/session?id=abc", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("session error = %d, want 409", res.StatusCode)
	}
	s.watchErr = nil
	res = doBody(http.MethodGet, "/api/session?id=abc", "", tabHeaders)
	if res.StatusCode != http.StatusOK || !strings.Contains(body(t, res), `"Work"`) {
		t.Fatalf("session ok = %d", res.StatusCode)
	}

	// /api/send: bad JSON, empty text error, then success.
	res = doBody(http.MethodPost, "/api/send", "{broken", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("send bad json = %d, want 400", res.StatusCode)
	}
	res = doBody(http.MethodPost, "/api/send", `{"text":"   "}`, tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("send empty text = %d, want 409", res.StatusCode)
	}
	res = doBody(http.MethodPost, "/api/send", `{"text":"hello"}`, tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("send ok = %d, want 200", res.StatusCode)
	}

	// /api/stop: missing same-origin header, error, then success.
	res = doBody(http.MethodPost, "/api/stop", "", map[string]string{clientHeader: validID})
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("stop without header = %d, want 403", res.StatusCode)
	}
	s.cancelErr = errors.New("stop failed")
	res = doBody(http.MethodPost, "/api/stop", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("stop error = %d, want 409", res.StatusCode)
	}
	s.cancelErr = nil
	res = doBody(http.MethodPost, "/api/stop", "", tabHeaders)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stop ok = %d, want 200", res.StatusCode)
	}

	// reply marshal error and fail with context.Canceled (503).
	reply(httptest.NewRecorder(), make(chan int))
	cancelRec := httptest.NewRecorder()
	fail(cancelRec, context.Canceled)
	if cancelRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("fail(context.Canceled) = %d, want 503", cancelRec.Code)
	}
}

type failAfterWriter struct {
	remaining int
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, errors.New("write broken")
	}
	w.remaining--
	return len(p), nil
}

type sseTestWriter struct {
	mu         sync.Mutex
	header     http.Header
	code       int
	buf        bytes.Buffer
	writeFailN int // 1-based write call that fails (0 = never)
	writes     int
	flushFailN int // 1-based flush call that fails (0 = never)
	flushes    int
	onFlush    func(n int)
}

func newSSETestWriter() *sseTestWriter {
	return &sseTestWriter{header: make(http.Header)}
}

func (w *sseTestWriter) Header() http.Header { return w.header }

func (w *sseTestWriter) WriteHeader(statusCode int) {
	w.mu.Lock()
	w.code = statusCode
	w.mu.Unlock()
}

func (w *sseTestWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	n := w.writes
	failAt := w.writeFailN
	if failAt > 0 && n >= failAt {
		w.mu.Unlock()
		return 0, errors.New("write failed")
	}
	written, err := w.buf.Write(p)
	w.mu.Unlock()
	return written, err
}

func (w *sseTestWriter) FlushError() error {
	w.mu.Lock()
	w.flushes++
	n := w.flushes
	failAt := w.flushFailN
	hook := w.onFlush
	w.mu.Unlock()
	if failAt > 0 && n >= failAt {
		return errors.New("flush failed")
	}
	if hook != nil {
		hook(n)
	}
	return nil
}

func TestSSEEventsStreamWriteEventAndClientQueueLifecycle(t *testing.T) {
	// writeEvent write errors on event line, data line, and empty-data line.
	if err := writeEvent(&failAfterWriter{remaining: 0}, sseEvent{event: "ended"}); err == nil {
		t.Fatal("expected writeEvent header failure")
	}
	if err := writeEvent(&failAfterWriter{remaining: 1}, sseEvent{event: "events", data: []byte("[]")}); err == nil {
		t.Fatal("expected writeEvent data-line failure")
	}
	if err := writeEvent(&failAfterWriter{remaining: 1}, sseEvent{event: "ended"}); err == nil {
		t.Fatal("expected writeEvent empty-data failure")
	}

	// Client callbacks: onEmit (valid + unmarshalable year 10000), onRestart, onEnded,
	// queue overflow, queued replay on subscribe, active subscriber delivery + backpressure,
	// double close, broadcast-after-close, and subscribe-after-close.
	live := make(chan plugin.SessionEvent, 8)
	s := &fakeSessions{live: live}
	p := fakeProfile("pythia")
	p.sessions = s
	front := newWebFront(home.Dir(t.TempDir()), p)

	cid := strings.Repeat("d", 43)
	req := httptest.NewRequest(http.MethodGet, "/api/events?client="+cid, nil)
	c := front.client(httptest.NewRecorder(), req)
	c.window.flush = time.Millisecond
	if _, err := c.window.Open(); err != nil {
		t.Fatal(err)
	}

	// Trigger unmarshalable Event (year 10000 fails time.Time.MarshalJSON), valid event, restart, and end.
	c.window.pass([]Event{{Kind: plugin.SessionAnswer, At: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}})
	live <- plugin.SessionEvent{Kind: plugin.SessionRestart, Text: "/new/ouro"}
	live <- plugin.SessionEvent{Kind: plugin.SessionAnswer, Text: "streamed"}
	close(live)

	// Wait until queued events arrive from stream goroutine ("restarting", "events", "ended").
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		n := len(c.queue)
		c.mu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Overflow the offline queue past webQueued, then subscribe to drain queued events.
	for range webQueued + 5 {
		c.broadcast(sseEvent{event: "events", data: []byte("[]")})
	}
	sub, unsub := c.subscribe()
	if got := len(sub); got != webQueued {
		t.Fatalf("queued replay len = %d, want %d", got, webQueued)
	}
	// Drain one so live broadcast delivers, then fill past buffer capacity to hit backpressure default.
	<-sub
	c.broadcast(sseEvent{event: "events", data: []byte("[1]")})
	c.broadcast(sseEvent{event: "events", data: []byte("[2]")}) // buffer full -> hits default
	unsub()

	c.close()
	c.close() // idempotent second close
	c.broadcast(sseEvent{event: "ended"})
	closedStream, closedCancel := c.subscribe()
	closedCancel()
	if _, ok := <-closedStream; ok {
		t.Fatal("subscribe on closed client returned open channel")
	}

	// Exercise front.events(rw, r) across initial flush failure, context cancel,
	// client close (!ok), message write failure, message flush failure, and ping paths.
	mkReq := func(ctx context.Context, id string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/events?client="+id, nil)
		return r.WithContext(ctx)
	}

	// 1. Initial flush failure.
	w1 := newSSETestWriter()
	w1.flushFailN = 1
	front.events(w1, mkReq(context.Background(), strings.Repeat("e", 43)))

	// 2. Context cancellation exits loop.
	ctx2, cancel2 := context.WithCancel(context.Background())
	w2 := newSSETestWriter()
	w2.onFlush = func(n int) {
		if n == 1 {
			cancel2()
		}
	}
	front.events(w2, mkReq(ctx2, strings.Repeat("f", 43)))

	// 3. Message delivery + flush success, followed by client close (!ok).
	id3 := strings.Repeat("g", 43)
	c3 := front.client(httptest.NewRecorder(), mkReq(context.Background(), id3))
	c3.broadcast(sseEvent{event: "ended"})
	w3 := newSSETestWriter()
	w3.onFlush = func(n int) {
		if n == 2 {
			go c3.close()
		}
	}
	front.events(w3, mkReq(context.Background(), id3))
	if !strings.Contains(w3.buf.String(), "event: ended") {
		t.Fatalf("expected ended event in stream, got %q", w3.buf.String())
	}

	// 4. writeEvent failure inside events loop.
	id4 := strings.Repeat("h", 43)
	c4 := front.client(httptest.NewRecorder(), mkReq(context.Background(), id4))
	c4.broadcast(sseEvent{event: "ended"})
	w4 := newSSETestWriter()
	w4.writeFailN = 1
	front.events(w4, mkReq(context.Background(), id4))

	// 5. Flush failure after writeEvent inside events loop.
	id5 := strings.Repeat("i", 43)
	c5 := front.client(httptest.NewRecorder(), mkReq(context.Background(), id5))
	c5.broadcast(sseEvent{event: "ended"})
	w5 := newSSETestWriter()
	w5.flushFailN = 2
	front.events(w5, mkReq(context.Background(), id5))

	// 6. Ping paths: write failure, flush failure, and normal ping followed by cancel.
	oldPing := webPingInterval
	webPingInterval = time.Millisecond
	t.Cleanup(func() { webPingInterval = oldPing })

	w6 := newSSETestWriter()
	w6.writeFailN = 1
	front.events(w6, mkReq(context.Background(), strings.Repeat("j", 43)))

	w7 := newSSETestWriter()
	w7.flushFailN = 2
	front.events(w7, mkReq(context.Background(), strings.Repeat("k", 43)))

	ctx8, cancel8 := context.WithCancel(context.Background())
	w8 := newSSETestWriter()
	w8.onFlush = func(n int) {
		if n >= 2 {
			cancel8()
		}
	}
	front.events(w8, mkReq(ctx8, strings.Repeat("l", 43)))
	if !strings.Contains(w8.buf.String(), ": ping") {
		t.Fatalf("expected ping in stream, got %q", w8.buf.String())
	}
}
