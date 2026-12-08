package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"ouroboros/internal/a2a"
	"ouroboros/internal/agent"
	"ouroboros/internal/chat"
	"ouroboros/internal/guard"
	"ouroboros/internal/home"
	"ouroboros/internal/media"
	"ouroboros/plugin"
)

// picture returns the bytes of a small PNG, as a screenshot of a tool would
// be.
func picture(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// shownSessions is a sessions service that records the pictures a tool shows.
type shownSessions struct {
	*fakeSessions
	mu    sync.Mutex
	shown []sent
	err   error
}

func (s *shownSessions) ShowPicture(_ context.Context, id, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shown = append(s.shown, sent{id, name, ""})
	return s.err
}

// showingLLM asks for the picture tool once, and then answers.
type showingLLM struct {
	mu    sync.Mutex
	calls int
}

func (l *showingLLM) Complete(_ context.Context, _ string, _ []chat.Message, _ []chat.Tool) (chat.Message, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.calls > 1 {
		return chat.Message{Role: "assistant", Content: "there it is"}, nil
	}
	return chat.Message{Role: "assistant", ToolCalls: []chat.ToolCall{{
		ID: "c1", Type: "function",
		Function: chat.FunctionCall{Name: plugin.GatewaySendImageTool, Arguments: `{}`},
	}}}, nil
}

// The window is a channel of the pictures an agent shows: the gateway tool
// reaches it, the picture is kept in the profile, and the window serves it.
// It is shown in the thread, also when the answer that made it works in a
// session of its own, which the window does not show.
func TestAPictureIsShownThroughTheGatewayTool(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shot.png")
	data := picture(t)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := home.Dir(filepath.Join(root, "profile"))
	store := pictures{dir: dir.Pictures()}
	files := &guard.Guard{Home: root, Workspace: root, Protected: func() ([]string, error) { return nil, nil }}
	sessions := &shownSessions{fakeSessions: &fakeSessions{}}
	out := pictureOutput(sessions, files, store, func(context.Context) bool { return true })
	bot := agent.New(&showingLLM{}, "test", "show pictures", plugin.NewTool(plugin.GatewaySendImageTool, "show a picture", nil,
		func(ctx context.Context, _ struct{}) (string, error) {
			return out.SendImage(ctx, plugin.GatewayImageRequest{Path: file})
		}))
	if _, err := bot.Run(context.Background(), "s1", "show me", agent.Observer{}); err != nil {
		t.Fatal(err)
	}
	// The conversation the call was made in, not the thread the window shows:
	// a session that works for the thread has its picture shown there by the
	// session service, see session.ShowPicture.
	if len(sessions.shown) != 1 || sessions.shown[0].id != "s1" || !pictureName.MatchString(sessions.shown[0].text) {
		t.Fatalf("shown %+v", sessions.shown)
	}
	name := sessions.shown[0].text
	if kept, err := os.ReadFile(filepath.Join(store.dir, name)); err != nil || !bytes.Equal(kept, data) {
		t.Fatalf("kept %d bytes, %v", len(kept), err)
	}
	res := httptest.NewRecorder()
	store.handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, mediaPath+name, nil))
	if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "image/png" || !bytes.Equal(res.Body.Bytes(), data) {
		t.Fatalf("served %d, %q, %d bytes", res.Code, res.Header().Get("Content-Type"), res.Body.Len())
	}
}

// A picture is kept once, under the name of what it is.
func TestPicturesKeepOneFilePerPicture(t *testing.T) {
	store := pictures{dir: filepath.Join(t.TempDir(), "pictures")}
	data := picture(t)
	first, created, err := store.keep(data)
	if err != nil || !created {
		t.Fatalf("kept %q, %v, %v", first, created, err)
	}
	second, again, err := store.keep(data)
	if err != nil || first != second || again {
		t.Fatalf("kept %q and %q (%v), %v", first, second, again, err)
	}
	if entries, err := os.ReadDir(store.dir); err != nil || len(entries) != 1 || entries[0].Name() != first {
		t.Fatalf("the directory holds %+v, %v", entries, err)
	}
}

// What is no picture the browser shows is refused, as is what is too large.
func TestPicturesRefuseWhatTheyCannot(t *testing.T) {
	store := pictures{dir: t.TempDir()}
	if _, _, err := store.keep(nil); err == nil {
		t.Fatal("an empty picture was kept")
	}
	if _, _, err := store.keep([]byte("<html>not a picture</html>")); err == nil {
		t.Fatal("what is no picture was kept")
	}
	big := make([]byte, media.MaxPictureBytes+1)
	copy(big, picture(t))
	if _, _, err := store.keep(big); err == nil {
		t.Fatal("a picture that is too large was kept")
	}
}

// The window serves the pictures it kept, and nothing else: no other name,
// no path, and nothing that is not a file there.
func TestPicturesServeOnlyThePictures(t *testing.T) {
	store := pictures{dir: t.TempDir()}
	name, _, err := store.keep(picture(t))
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(store.dir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/app.js",
		mediaPath,
		mediaPath + "..%2Fapp.js",
		mediaPath + strings.Repeat("a", 64) + ".png", // not kept
		mediaPath + name + "/x",
	} {
		res := httptest.NewRecorder()
		store.handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
		if res.Code != http.StatusNotFound {
			t.Fatalf("%s is served as %d", path, res.Code)
		}
	}
}

// A picture is shown in the conversation that works, and only through a node
// that can show it.
func TestShowPictureNeedsAPathOrAnAttachment(t *testing.T) {
	store := pictures{dir: t.TempDir()}
	out := pictureOutput(&fakeSessions{}, nil, store, func(context.Context) bool { return true })
	if _, err := out.SendImage(context.Background(), plugin.GatewayImageRequest{}); err == nil || !strings.Contains(err.Error(), "either a path or an attachment") {
		t.Fatalf("nothing to show: %v", err)
	}
	if _, err := out.SendImage(context.Background(), plugin.GatewayImageRequest{Path: "a.png", Attachment: 1}); err == nil || !strings.Contains(err.Error(), "either a path or an attachment") {
		t.Fatalf("both a path and an attachment: %v", err)
	}
}

// The result of the call is what the agent is told: the name it can show
// again, not the picture.
func TestShowPictureAnswersWithTheName(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shot.png")
	data := picture(t)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	store := pictures{dir: filepath.Join(root, "pictures")}
	files := &guard.Guard{Home: root, Workspace: root, Protected: func() ([]string, error) { return nil, nil }}
	sessions := &shownSessions{fakeSessions: &fakeSessions{}}
	out := pictureOutput(sessions, files, store, func(context.Context) bool { return true })
	var result string
	bot := agent.New(&showingLLM{}, "test", "show pictures", plugin.NewTool(plugin.GatewaySendImageTool, "show a picture", nil,
		func(ctx context.Context, _ struct{}) (string, error) {
			var err error
			result, err = out.SendImage(ctx, plugin.GatewayImageRequest{Path: file})
			return result, err
		}))
	if _, err := bot.Run(context.Background(), "s1", "show me", agent.Observer{}); err != nil {
		t.Fatal(err)
	}
	var told struct {
		Picture string `json:"picture"`
		Bytes   int    `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(result), &told); err != nil {
		t.Fatalf("the result %q: %v", result, err)
	}
	if told.Picture != sessions.shown[0].text || told.Bytes != len(data) {
		t.Fatalf("told %+v, shown %+v", told, sessions.shown)
	}
}

// A call that shows nothing leaves no picture behind: no file for a node that
// cannot show one, and none for a conversation that is not there.
func TestShowPictureLeavesNoFileBehind(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shot.png")
	if err := os.WriteFile(file, picture(t), 0o600); err != nil {
		t.Fatal(err)
	}
	files := &guard.Guard{Home: root, Workspace: root, Protected: func() ([]string, error) { return nil, nil }}
	// shown runs the tool of out once, and returns what showing the picture
	// came to: the agent hands the error of a tool back to the model, not out.
	shown := func(out plugin.GatewayOutput) error {
		t.Helper()
		var toolErr error
		bot := agent.New(&showingLLM{}, "test", "show pictures", plugin.NewTool(plugin.GatewaySendImageTool, "show a picture", nil,
			func(ctx context.Context, _ struct{}) (string, error) {
				_, toolErr = out.SendImage(ctx, plugin.GatewayImageRequest{Path: file})
				return "", toolErr
			}))
		if _, err := bot.Run(context.Background(), "s1", "show me", agent.Observer{}); err != nil {
			t.Fatal(err)
		}
		return toolErr
	}
	empty := func(dir string) bool {
		t.Helper()
		entries, err := os.ReadDir(dir)
		return errors.Is(err, os.ErrNotExist) || (err == nil && len(entries) == 0)
	}

	// A sessions service that cannot show pictures at all.
	store := pictures{dir: filepath.Join(root, "none", "pictures")}
	if err := shown(pictureOutput(&fakeSessions{}, files, store, func(context.Context) bool { return true })); err == nil || !strings.Contains(err.Error(), "cannot show pictures") {
		t.Fatalf("a node without pictures: %v", err)
	}
	if !empty(store.dir) {
		t.Fatalf("a node that cannot show a picture kept one in %s", store.dir)
	}

	// One that can, but whose conversation is gone.
	store = pictures{dir: filepath.Join(root, "gone", "pictures")}
	if err := shown(pictureOutput(&shownSessions{fakeSessions: &fakeSessions{}, err: plugin.ErrNoSession}, files, store, func(context.Context) bool { return true })); !errors.Is(err, plugin.ErrNoSession) {
		t.Fatalf("a conversation that is not there: %v", err)
	}
	if !empty(store.dir) {
		t.Fatalf("a picture nothing shows was kept in %s", store.dir)
	}
}

// blockingSessions is a sessions service whose ShowPicture waits until the
// test lets it go, so that two calls of one picture overlap.
type blockingSessions struct {
	*fakeSessions
	entered chan string
	release chan struct{}
	err     map[string]error
}

func (s *blockingSessions) ShowPicture(_ context.Context, id, _ string) error {
	s.entered <- id
	<-s.release
	return s.err[id]
}

// Two calls of the same picture can run at once. One that fails afterwards must
// not take away the file the other one showed.
func TestAFailedCallKeepsThePictureAnotherShows(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "shot.png")
	data := picture(t)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	files := &guard.Guard{Home: root, Workspace: root, Protected: func() ([]string, error) { return nil, nil }}
	store := pictures{dir: filepath.Join(root, "pictures")}
	// The calls wait for each other, so that both have kept the picture before
	// either of them is done with it.
	entered := make(chan string, 2)
	release := make(chan struct{})
	sessions := &blockingSessions{
		fakeSessions: &fakeSessions{},
		entered:      entered,
		release:      release,
		err:          map[string]error{"gone": plugin.ErrNoSession},
	}
	out := pictureOutput(sessions, files, store, func(context.Context) bool { return true })
	show := func(id string) error {
		var toolErr error
		bot := agent.New(&showingLLM{}, "test", "show pictures", plugin.NewTool(plugin.GatewaySendImageTool, "show a picture", nil,
			func(ctx context.Context, _ struct{}) (string, error) {
				_, toolErr = out.SendImage(ctx, plugin.GatewayImageRequest{Path: file})
				return "", toolErr
			}))
		if _, err := bot.Run(context.Background(), id, "show me", agent.Observer{}); err != nil {
			return err
		}
		return toolErr
	}
	done := make(chan error, 2)
	go func() { done <- show("gone") }()
	if id := <-entered; id != "gone" {
		t.Fatalf("the first call is %q", id)
	}
	go func() { done <- show("owner") }()
	if id := <-entered; id != "owner" {
		t.Fatalf("the second call is %q", id)
	}
	close(release)
	// The two calls finish in either order.
	var nothing, shown int
	for range 2 {
		switch err := <-done; {
		case errors.Is(err, plugin.ErrNoSession):
			nothing++
		case err == nil:
			shown++
		default:
			t.Fatalf("a call of the same picture: %v", err)
		}
	}
	if nothing != 1 || shown != 1 {
		t.Fatalf("%d calls showed nothing and %d showed it", nothing, shown)
	}
	if entries, err := os.ReadDir(store.dir); err != nil || len(entries) != 1 {
		t.Fatalf("the picture of the call that showed it is gone: %v, %v", entries, err)
	}
}

type stubTempPicture struct {
	name     string
	chmodErr error
	writeErr error
	closeErr error
}

func (s *stubTempPicture) Name() string                { return s.name }
func (s *stubTempPicture) Chmod(os.FileMode) error     { return s.chmodErr }
func (s *stubTempPicture) Write(p []byte) (int, error) { return len(p), s.writeErr }
func (s *stubTempPicture) Close() error                { return s.closeErr }

type badStatFile struct{ err error }

func (b badStatFile) Stat() (fs.FileInfo, error) { return nil, b.err }
func (b badStatFile) Read([]byte) (int, error)   { return 0, nil }
func (b badStatFile) Close() error               { return nil }

func TestPictureKeepHandlerAndReadErrors(t *testing.T) {
	root := t.TempDir()
	data := picture(t)

	// done on an untracked picture does nothing.
	pictures{dir: root}.done("untracked.png", false, false)

	// handler refuses a directory even if its name matches pictureName.
	dirStore := pictures{dir: filepath.Join(root, "served")}
	fakeDirName := strings.Repeat("b", 64) + ".png"
	if err := os.MkdirAll(filepath.Join(dirStore.dir, fakeDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	dirStore.handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, mediaPath+fakeDirName, nil))
	if res.Code != http.StatusNotFound {
		t.Fatalf("directory served as %d, want 404", res.Code)
	}

	// MkdirAll failure when p.dir sits beneath a regular file.
	blocker := filepath.Join(root, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (pictures{dir: filepath.Join(blocker, "pics")}).keep(data); err == nil {
		t.Fatal("keep succeeded beneath a regular file")
	}

	// CreateTemp, Chmod, Write, Close, and Rename failures in keep.
	oldCreate := createPictureTemp
	oldRename := renamePicture
	t.Cleanup(func() {
		createPictureTemp = oldCreate
		renamePicture = oldRename
	})

	boom := errors.New("io failed")
	tmpPath := filepath.Join(root, "tmp-pic")
	for _, tc := range []struct {
		name   string
		create func(string, string) (pictureTempFile, error)
		rename func(string, string) error
	}{
		{
			name:   "create",
			create: func(string, string) (pictureTempFile, error) { return nil, boom },
			rename: oldRename,
		},
		{
			name: "chmod",
			create: func(string, string) (pictureTempFile, error) {
				return &stubTempPicture{name: tmpPath, chmodErr: boom}, nil
			},
			rename: oldRename,
		},
		{
			name: "write",
			create: func(string, string) (pictureTempFile, error) {
				return &stubTempPicture{name: tmpPath, writeErr: boom}, nil
			},
			rename: oldRename,
		},
		{
			name: "close",
			create: func(string, string) (pictureTempFile, error) {
				return &stubTempPicture{name: tmpPath, closeErr: boom}, nil
			},
			rename: oldRename,
		},
		{
			name:   "rename",
			create: oldCreate,
			rename: func(string, string) error { return boom },
		},
	} {
		createPictureTemp = tc.create
		renamePicture = tc.rename
		if _, _, err := (pictures{dir: filepath.Join(root, tc.name)}).keep(data); !errors.Is(err, boom) {
			t.Fatalf("keep(%s) = %v, want %v", tc.name, err, boom)
		}
	}
	createPictureTemp = oldCreate
	renamePicture = oldRename

	// readPicture error paths: nil guard, checker failure, protected refusal,
	// missing file, Stat error, non-regular file, and oversized file.
	if _, err := readPicture(context.Background(), nil, "a.png"); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("readPicture with nil guard = %v", err)
	}
	badGuard := &guard.Guard{
		Home:      root,
		Workspace: root,
		Protected: func() ([]string, error) { return nil, boom },
	}
	if _, err := readPicture(context.Background(), badGuard, "a.png"); !errors.Is(err, boom) {
		t.Fatalf("readPicture with broken guard = %v", err)
	}

	secret := filepath.Join(root, "secret.png")
	if err := os.WriteFile(secret, data, 0o600); err != nil {
		t.Fatal(err)
	}
	files := &guard.Guard{
		Home:      filepath.Join(root, "home"),
		Workspace: root,
		Protected: func() ([]string, error) { return []string{secret}, nil },
	}
	if _, err := readPicture(context.Background(), files, secret); err == nil {
		t.Fatal("readPicture allowed protected path")
	}
	if _, err := readPicture(context.Background(), files, filepath.Join(root, "missing.png")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readPicture missing = %v", err)
	}
	subDir := filepath.Join(root, "folder")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readPicture(context.Background(), files, subDir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("readPicture directory = %v", err)
	}
	huge := filepath.Join(root, "huge.png")
	if err := os.WriteFile(huge, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(huge, media.MaxPictureBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readPicture(context.Background(), files, huge); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("readPicture oversized = %v", err)
	}

	validFile := filepath.Join(root, "valid.png")
	if err := os.WriteFile(validFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	oldOpen := openPicture
	t.Cleanup(func() { openPicture = oldOpen })
	openPicture = func(string) (fs.File, error) { return badStatFile{err: boom}, nil }
	if _, err := readPicture(context.Background(), files, validFile); !errors.Is(err, boom) {
		t.Fatalf("readPicture stat failure = %v", err)
	}
	openPicture = oldOpen
}

func TestShowPictureAttachmentsOriginAndContextChecks(t *testing.T) {
	root := t.TempDir()
	data := picture(t)
	store := pictures{dir: filepath.Join(root, "pictures")}
	files := &guard.Guard{
		Home:      filepath.Join(root, "home"),
		Workspace: root,
		Protected: func() ([]string, error) { return nil, nil },
	}
	sessions := &shownSessions{fakeSessions: &fakeSessions{}}
	out := pictureOutput(sessions, files, store, func(context.Context) bool { return true })

	// Peer origin is refused.
	peerCtx := a2a.WithOrigin(context.Background(), a2a.Origin{PublicKey: "peer"})
	if _, err := out.SendImage(peerCtx, plugin.GatewayImageRequest{Path: "a.png"}); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("peer SendImage = %v", err)
	}

	// Outside of an answer (empty ContextID) is refused.
	if _, err := out.SendImage(context.Background(), plugin.GatewayImageRequest{Path: "a.png"}); err == nil || !strings.Contains(err.Error(), "while an answer is on its way") {
		t.Fatalf("outside-answer SendImage = %v", err)
	}

	runTool := func(ctx context.Context, req plugin.GatewayImageRequest) (string, error) {
		t.Helper()
		var got string
		var toolErr error
		bot := agent.New(&showingLLM{}, "test", "show pictures", plugin.NewTool(plugin.GatewaySendImageTool, "show a picture", nil,
			func(c context.Context, _ struct{}) (string, error) {
				got, toolErr = out.SendImage(c, req)
				return got, toolErr
			}))
		if _, err := bot.Run(ctx, "s1", "show me", agent.Observer{}); err != nil {
			t.Fatal(err)
		}
		return got, toolErr
	}

	// Path read failure propagates out of showPicture.
	if _, err := runTool(context.Background(), plugin.GatewayImageRequest{Path: filepath.Join(root, "missing.png")}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path = %v", err)
	}

	// Out-of-range attachment is refused.
	withImg := func(raw []byte) context.Context {
		return agent.WithInputMessages(context.Background(), []chat.Message{{
			Role:    "user",
			Content: "here",
			Images:  []chat.Image{{Type: "image/png", Data: raw}},
		}})
	}
	if _, err := runTool(withImg(data), plugin.GatewayImageRequest{Attachment: 2}); err == nil || !strings.Contains(err.Error(), "no such image attachment") {
		t.Fatalf("out-of-range attachment = %v", err)
	}

	// Unsupported attachment bytes fail in store.keep.
	if _, err := runTool(withImg([]byte("not an image")), plugin.GatewayImageRequest{Attachment: 1}); err == nil || !strings.Contains(err.Error(), "supported pictures") {
		t.Fatalf("invalid attachment bytes = %v", err)
	}

	// Valid attachment succeeds and records the picture.
	got, err := runTool(withImg(data), plugin.GatewayImageRequest{Attachment: 1})
	if err != nil || !strings.Contains(got, ".png") {
		t.Fatalf("valid attachment = %q, %v", got, err)
	}
}
