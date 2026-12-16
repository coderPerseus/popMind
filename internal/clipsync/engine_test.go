package clipsync

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"popmind/internal/clipboard"
)

// fakeR2 is an in-memory S3 bucket: ListObjectsV2, GET, HEAD and PUT.
type fakeR2 struct {
	mu          sync.Mutex
	objects     map[string][]byte
	puts        int
	legacyReads int
}

func (f *fakeR2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/popmind-sync")
	key = strings.TrimPrefix(key, "/")
	if r.Method == http.MethodGet {
		requested := key + r.URL.Query().Get("prefix")
		if strings.HasPrefix(requested, legacyItemsPrefix) || strings.HasPrefix(requested, pinboardsPrefix) {
			f.legacyReads++
		}
	}
	switch {
	case r.Method == http.MethodGet && key == "":
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
		for _, k := range keys {
			fmt.Fprintf(w, "<Contents><Key>%s</Key><LastModified>2026-01-02T03:04:05.000Z</LastModified><Size>%d</Size></Contents>", k, len(f.objects[k]))
		}
		fmt.Fprint(w, "</ListBucketResult>")
	case r.Method == http.MethodGet, r.Method == http.MethodHead:
		data, ok := f.objects[key]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		if r.Method == http.MethodGet {
			w.Write(data)
		}
	case r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objects[key] = data
		f.puts++
	}
}

func samplePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for i := range img.Pix {
		img.Pix[i] = byte(i)
	}
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func testDevices(t *testing.T) (*fakeR2, Options, Options) {
	t.Helper()
	fake := &fakeR2{objects: map[string][]byte{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	creds := Credentials{AccountID: "0123456789abcdef0123456789abcdef", Bucket: "popmind-sync", AccessKeyID: "k",
		SecretAccessKey: "s", EncryptionKey: bytes.Repeat([]byte{3}, 32)}
	device := func() Options {
		store, err := clipboard.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		r := NewR2(creds)
		r.Endpoint = srv.URL
		return Options{Store: store, Remote: r, Credentials: creds, MaxImage: 10 << 20}
	}
	return fake, device(), device()
}

func TestSyncBetweenTwoMacs(t *testing.T) {
	fake, first, second := testDevices(t)
	a, b := first.Store, second.Store
	textID, _ := a.CreateText("hello from Mac A")
	linkID, _ := a.CreateText("https://github.com/egoist/mygo")
	pngData := samplePNG()
	imgID, _, err := a.Ingest(clipboard.Record{Kind: clipboard.KindImage, Fingerprint: "img:x", ImagePNG: pngData, ImageWidth: 8, ImageHeight: 6,
		Reps: []clipboard.Representation{{UTI: "public.png", Data: pngData}}, ByteSize: int64(len(pngData)), CopiedAt: time.Now().UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Rename(textID, "greeting")
	pb, _ := a.CreatePinboard("工作", "orange")
	_ = a.AddToPinboard(pb.ID, []string{textID, imgID})

	sumA := Push(t.Context(), first, []string{textID, linkID, imgID})
	if !sumA.OK || sumA.Uploaded != 3 {
		t.Fatalf("A: %+v", sumA)
	}
	sumB := receive(t.Context(), second, sharedPrefix)
	if !sumB.OK || sumB.Received != 3 || sumB.PinboardsChange != 0 || sumB.Uploaded != 0 {
		t.Fatalf("B: %+v", sumB)
	}
	items, _ := b.Search(clipboard.Query{Limit: 50})
	if len(items) != 3 {
		t.Fatalf("B has %d items", len(items))
	}
	var gotImage, gotTitle bool
	for _, it := range items {
		gotImage = gotImage || (it.Kind == clipboard.KindImage && it.ImageWidth == 8 && len(b.Thumbnail(it)) > 0)
		gotTitle = gotTitle || it.CustomTitle == "greeting"
	}
	if !gotImage || !gotTitle {
		t.Fatalf("image %v title %v", gotImage, gotTitle)
	}
	pins := b.Pinboards()
	if len(pins) != 0 {
		t.Fatalf("pinboards %+v", pins)
	}

	// Nothing new: no uploads, no downloads.
	puts := fake.puts
	again := receive(t.Context(), first, sharedPrefix)
	if !again.OK || again.Uploaded != 0 || again.Received != 0 || fake.puts != puts {
		t.Fatalf("second run %+v puts %d→%d", again, puts, fake.puts)
	}
	// B shares a new item: A receives just that.
	reply, _ := b.CreateText("reply from Mac B")
	if res := Push(t.Context(), second, []string{reply}); !res.OK || res.Uploaded != 1 {
		t.Fatal(res)
	}
	if s := receive(t.Context(), first, sharedPrefix); s.Received != 1 {
		t.Fatalf("A received %d", s.Received)
	}

	// A wrong key is told apart.
	wrong := first.Credentials
	wrong.EncryptionKey = bytes.Repeat([]byte{9}, 32)
	r := NewR2(wrong)
	r.Endpoint = first.Remote.Endpoint
	if s := receive(t.Context(), Options{Store: a, Remote: r, Credentials: wrong}, sharedPrefix); s.ErrorCode != ErrWrongKey {
		t.Fatalf("wrong key: %+v", s)
	}
}

// Sharing the same item again does not create a duplicate.
func TestPushSingleItem(t *testing.T) {
	_, first, second := testDevices(t)
	a, b := first.Store, second.Store
	chosen, _ := a.CreateText("only this one")
	_, _ = a.CreateText("not this one")

	res := Push(t.Context(), first, []string{chosen})
	if !res.OK || res.Uploaded != 1 {
		t.Fatalf("push %+v", res)
	}
	if again := Push(t.Context(), first, []string{chosen}); !again.OK || again.Existing != 1 || again.Uploaded != 0 {
		t.Fatalf("second push %+v", again)
	}
	sum := receive(t.Context(), second, sharedPrefix)
	items, _ := b.Search(clipboard.Query{Limit: 10})
	if !sum.OK || sum.Received != 1 || len(items) != 1 || items[0].Preview != "only this one" {
		t.Fatalf("B received %+v %d", sum, len(items))
	}
}

// Opening the panel on either device must never export unrelated history.
func TestReceiveDoesNotPush(t *testing.T) {
	fake, a, b := testDevices(t)
	ctx := t.Context()
	text := func(o Options, s string) string {
		id, err := o.Store.CreateText(s)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	selected := text(a, "explicit")
	other := text(a, "private on A")
	text(b, "private on B")
	pin, err := a.Store.CreatePinboard("private collection", "gray")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.AddToPinboard(pin.ID, []string{other}); err != nil {
		t.Fatal(err)
	}
	if s := receive(ctx, a, sharedPrefix); !s.OK || s.Uploaded != 0 || fake.puts != 0 {
		t.Fatalf("A opened panel before sharing: %+v, writes=%d", s, fake.puts)
	}
	if res := Push(ctx, a, []string{selected}); !res.OK || res.Uploaded != 1 {
		t.Fatal(res)
	}
	puts := fake.puts
	for _, o := range []Options{a, b, b, a} {
		if s := receive(ctx, o, sharedPrefix); !s.OK || s.Uploaded != 0 || fake.puts != puts {
			t.Fatalf("receive wrote to cloud: %+v, writes=%d", s, fake.puts-puts)
		}
	}
	items, _ := b.Store.Search(clipboard.Query{Limit: 10})
	if len(items) != 2 || a.Store.Count() != 2 || len(b.Store.Pinboards()) != 0 {
		t.Fatalf("A=%d B=%d pins=%d", a.Store.Count(), len(items), len(b.Store.Pinboards()))
	}
	got := map[string]bool{}
	for _, item := range items {
		got[item.Preview] = true
	}
	if !got["explicit"] || !got["private on B"] {
		t.Fatal("B received the wrong selection")
	}
}

// Exercise the same service methods as the timer and the import confirmation
// without accessing real credentials or sending requests outside the process.
func (f *fakeR2) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestLegacyHistoryRequiresExplicitImport(t *testing.T) {
	fake, a, b := testDevices(t)
	transport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = transport })
	sender, receiver := NewService(a.Store), NewService(b.Store)
	sender.setKey(a.Credentials.Encode())
	receiver.setKey(b.Credentials.Encode())
	k, err := deriveKeys(a.Credentials.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	seed := func(key string, payload any) {
		data, err := pack(payload)
		if err != nil {
			t.Fatal(err)
		}
		fake.objects[key] = k.seal(data)
	}
	legacy := func(text string) string {
		rec := clipboard.TextRecord(text, 1)
		key := k.remoteName("item", rec.Fingerprint)
		seed(legacyItemsPrefix+key, itemPayload{V: payloadVersion, FP: rec.Fingerprint, Kind: rec.Kind, Text: text})
		return key
	}
	private := legacy("old automatic upload")
	shared := legacy("chosen again")
	seed(pinboardsPrefix+k.remoteName("pinboard", "older"), pinboardPayload{V: payloadVersion, Name: "older", Items: []string{shared, private}})
	chosen, err := a.Store.CreateText("chosen again")
	if err != nil {
		t.Fatal(err)
	}
	if s := receiver.Receive(); !s.OK || s.Received != 0 || fake.legacyReads != 0 || fake.puts != 0 {
		t.Fatalf("unexpected history access %+v", s)
	}
	if res := sender.Push([]string{chosen}); !res.OK || res.Uploaded != 1 {
		t.Fatal(res)
	}
	puts := fake.puts
	if s := receiver.Receive(); !s.OK || s.Received != 1 || b.Store.Count() != 1 || fake.legacyReads != 0 || len(b.Store.Pinboards()) != 0 {
		t.Fatalf("shared and legacy records mixed: %+v", s)
	}
	if s := receiver.ImportHistory(); !s.OK || !s.History || s.Received != 1 || s.PinboardsChange != 1 || b.Store.Count() != 2 {
		t.Fatalf("manual import: %+v", s)
	}
	if pins := b.Store.Pinboards(); len(pins) != 1 || pins[0].ItemCount != 2 {
		t.Fatalf("imported collections: %+v", pins)
	}
	if s := receiver.ImportHistory(); !s.OK || s.Received != 0 || s.PinboardsChange != 0 {
		t.Fatalf("repeat import: %+v", s)
	}
	reads := fake.legacyReads
	if reads == 0 {
		t.Fatal("history was never read")
	}
	legacy("later upload from an older client")
	if s := receiver.Receive(); !s.OK || s.Received != 0 || fake.legacyReads != reads || fake.puts != puts || b.Store.Count() != 2 {
		t.Fatalf("manual import changed future automatic checks: %+v", s)
	}
}

func TestReceiveRejectsUnmarkedHistory(t *testing.T) {
	fake, _, b := testDevices(t)
	k, err := deriveKeys(b.Credentials.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	record := clipboard.TextRecord("old item", 1)
	data, err := pack(itemPayload{V: payloadVersion, FP: record.Fingerprint, Kind: record.Kind, Text: record.PlainText})
	if err != nil {
		t.Fatal(err)
	}
	fake.objects[sharedPrefix+k.remoteName("item", record.Fingerprint)] = k.seal(data)
	if s := receive(t.Context(), b, sharedPrefix); !s.OK || s.Received != 0 || s.Skipped != 1 || b.Store.Count() != 0 || fake.puts != 0 {
		t.Fatal(s)
	}
}

func TestDeletedSharesStayDeleted(t *testing.T) {
	_, a, b := testDevices(t)
	id, err := a.Store.CreateText("share then delete")
	if err != nil {
		t.Fatal(err)
	}
	if res := Push(t.Context(), a, []string{id}); !res.OK || res.Uploaded != 1 {
		t.Fatal(res)
	}
	if s := receive(t.Context(), b, sharedPrefix); !s.OK || s.Received != 1 {
		t.Fatal(s)
	}
	for _, o := range []Options{a, b} {
		items, _ := o.Store.Search(clipboard.Query{Limit: 10})
		if len(items) != 1 {
			t.Fatal(len(items))
		}
		if _, err := o.Store.Delete([]string{items[0].ID}); err != nil {
			t.Fatal(err)
		}
		if n := o.Store.Purge(-time.Second); n != 1 {
			t.Fatal(n)
		}
		if s := receive(t.Context(), o, sharedPrefix); !s.OK || s.Received != 0 || o.Store.Count() != 0 {
			t.Fatalf("deleted share returned: %+v", s)
		}
	}
}

// A failed download must not hide that item permanently or block other shares.
func TestReceiveRetriesFailedItem(t *testing.T) {
	fake, a, b := testDevices(t)
	var ids []string
	for _, text := range []string{"first", "second"} {
		id, err := a.Store.CreateText(text)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if res := Push(t.Context(), a, ids); !res.OK || res.Uploaded != 2 {
		t.Fatal(res)
	}
	puts := fake.puts
	k, err := deriveKeys(a.Credentials.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	blocked := sharedPrefix + k.remoteName("item", clipboard.TextRecord("first", 1).Fingerprint)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, blocked) {
			http.Error(w, "unavailable", http.StatusForbidden)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer server.Close()
	original := b.Remote.Endpoint
	b.Remote.Endpoint = server.URL
	if s := receive(t.Context(), b, sharedPrefix); s.OK || s.Received != 1 || s.ErrorCode != ErrAuth {
		t.Fatal(s)
	}
	b.Remote.Endpoint = original
	if s := receive(t.Context(), b, sharedPrefix); !s.OK || s.Received != 1 || b.Store.Count() != 2 || fake.puts != puts {
		t.Fatal(s)
	}
}
