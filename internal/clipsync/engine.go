package clipsync

import (
	"context"
	"errors"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"popmind/internal/clipboard"
	"popmind/internal/logx"
)

const (
	sharedPrefix      = "shared/" // Only explicit selections are written here.
	legacyItemsPrefix = "items/"  // Older clients mixed manual and automatic uploads.
	blobsPrefix       = "blobs/"
	pinboardsPrefix   = "pinboards/"
	checkKey          = "meta/check"
	checkPlain        = "popmind-sync-check-v1"

	concurrency  = 12
	importBatch  = 60
	maxExtraRep  = 2 << 20
	syncDeadline = 10 * time.Minute
)

var textUTIs = map[string]bool{"public.utf8-plain-text": true, "public.utf16-plain-text": true, "public.html": true}

// Error codes the UI shows (clip.panel.sync.error.*).
const (
	ErrNotConfigured = "not_configured"
	ErrInvalidKey    = "invalid_key"
	ErrAccount       = "account_required"
	ErrAuth          = "auth_failed"
	ErrBucket        = "bucket_missing"
	ErrWrongKey      = "wrong_key"
	ErrNetwork       = "network"
	ErrBusy          = "busy"
	ErrUnknown       = "unknown"
)

// Error is a failed sync with a code for the UI.
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Code + ": " + e.Err.Error()
	}
	return e.Code
}

func asSyncError(err error) *Error {
	var se *Error
	if errors.As(err, &se) {
		return se
	}
	var re *R2Error
	if errors.As(err, &re) {
		switch {
		case re.Code == "NoSuchBucket":
			return &Error{ErrBucket, err}
		case re.Status == 401 || re.Status == 403:
			return &Error{ErrAuth, err}
		}
		return &Error{ErrUnknown, err}
	}
	var ne net.Error
	if errors.As(err, &ne) || strings.Contains(err.Error(), "no such host") || strings.Contains(err.Error(), "connection") {
		return &Error{ErrNetwork, err}
	}
	return &Error{ErrUnknown, err}
}

// Summary is the result of a sync.
type Summary struct {
	OK              bool   `json:"ok"`
	History         bool   `json:"history,omitempty"`
	Received        int    `json:"received"`
	Uploaded        int    `json:"uploaded"`
	PinboardsChange int    `json:"pinboardsChanged"`
	Skipped         int    `json:"skipped"`
	ErrorCode       string `json:"errorCode,omitempty"`
	ErrorMessage    string `json:"errorMessage,omitempty"`
	FinishedAt      int64  `json:"finishedAt"`
	TookMs          int64  `json:"tookMs"`
}

// verify checks the credentials and that the bucket's data was sealed with this key; initialize writes the
// check object into an empty bucket (the first Mac).
func verify(ctx context.Context, r *R2, c Credentials, initialize bool) (keys, bool, error) {
	k, err := deriveKeys(c.EncryptionKey)
	if err != nil {
		return k, false, err
	}
	data, err := r.Get(ctx, checkKey)
	if err != nil {
		return k, false, asSyncError(err)
	}
	if data != nil {
		plain, err := k.unseal(data)
		if err != nil || string(plain) != checkPlain {
			return k, false, &Error{ErrWrongKey, errors.New("bucket data was encrypted with a different sync key")}
		}
		return k, false, nil
	}
	if initialize {
		if err := r.Put(ctx, checkKey, k.seal([]byte(checkPlain))); err != nil {
			return k, false, asSyncError(err)
		}
		return k, true, nil
	}
	return k, false, nil
}

// mapLimit runs fn over n indexes with at most limit at once.
func mapLimit(n, limit int, fn func(i int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// Options of a sync.
type Options struct {
	Store       *clipboard.Store
	Remote      *R2
	Credentials Credentials
	MaxImage    int64
}

// The legacy prefix is used only after the user confirms a history import.
func receive(ctx context.Context, o Options, prefix string) Summary {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, syncDeadline)
	defer cancel()
	sum := Summary{History: prefix == legacyItemsPrefix}
	err := pull(ctx, o, prefix, &sum)
	if err != nil {
		se := asSyncError(err)
		sum.ErrorCode, sum.ErrorMessage = se.Code, se.Error()
		logx.Warn("[clip-sync] failed", "code", se.Code, "err", se.Err)
	} else {
		sum.OK = true
	}
	sum.FinishedAt, sum.TookMs = time.Now().UnixMilli(), time.Since(started).Milliseconds()
	logx.Info("[clip-sync] received", "history", sum.History, "ok", sum.OK, "received", sum.Received,
		"pinboards", sum.PinboardsChange, "skipped", sum.Skipped, "ms", sum.TookMs)
	return sum
}

func name(key, prefix string) string { return strings.TrimPrefix(key, prefix) }

func pull(ctx context.Context, o Options, prefix string, sum *Summary) error {
	r, store := o.Remote, o.Store
	k, _, err := verify(ctx, r, o.Credentials, false)
	if err != nil {
		return err
	}

	remoteItems, err := r.List(ctx, prefix)
	if err != nil {
		return err
	}
	known := store.SyncKnownKeys()
	var fresh []Object
	for _, ob := range remoteItems {
		if strings.HasPrefix(ob.Key, prefix) && !known[name(ob.Key, prefix)] {
			fresh = append(fresh, ob)
		}
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].LastModified.Before(fresh[j].LastModified) })
	logx.Info("[clip-sync] pull plan", "remoteItems", len(remoteItems), "history", sum.History, "known", len(known), "fresh", len(fresh))

	// Received items are new content: newest upload on top, with "now"-based times.
	base := time.Now().UnixMilli() - int64(len(fresh))
	var firstErr error
	for start := 0; start < len(fresh); start += importBatch {
		batch := fresh[start:min(len(fresh), start+importBatch)]
		got := make([]*clipboard.Incoming, len(batch))
		errs := make([]error, len(batch))
		mapLimit(len(batch), concurrency, func(i int) {
			got[i], errs[i] = download(ctx, r, k, batch[i].Key)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var incoming []clipboard.Incoming
		for i, in := range got {
			// Keep successful downloads. Failed objects remain unseen for the next check.
			if errs[i] != nil && firstErr == nil {
				firstErr = errs[i]
			}
			if in == nil {
				sum.Skipped++
				continue
			}
			in.RemoteKey = name(batch[i].Key, prefix)
			in.Record.CopiedAt = base + int64(start+i+1)
			incoming = append(incoming, *in)
		}
		sum.Received += len(store.SyncImportItems(incoming))
	}

	if firstErr != nil || !sum.History {
		return firstErr
	}
	// Collections belong to the legacy history, never to a manual share.
	pinObjects, err := r.List(ctx, pinboardsPrefix)
	if err != nil {
		return err
	}
	remotePins := make([]pinboardPayload, len(pinObjects))
	errs := make([]error, len(pinObjects))
	mapLimit(len(pinObjects), concurrency, func(i int) {
		data, err := r.Get(ctx, pinObjects[i].Key)
		if err != nil || data == nil {
			errs[i] = err
			return
		}
		plain, err := k.unseal(data)
		if err != nil {
			return
		}
		p, err := decodePinboard(plain)
		if err != nil {
			logx.Warn("[clip-sync] pinboard unreadable", "err", err)
			return
		}
		remotePins[i] = p
	})
	for i, p := range remotePins {
		if errs[i] != nil {
			return errs[i]
		}
		if p.Name == "" {
			sum.Skipped++
			continue
		}
		key := name(pinObjects[i].Key, pinboardsPrefix)
		if created, added := store.SyncApplyPinboard(key, p.Name, p.Color, p.Items); created || added > 0 {
			sum.PinboardsChange++
		}
	}

	return nil
}

func download(ctx context.Context, r *R2, k keys, key string) (*clipboard.Incoming, error) {
	data, err := r.Get(ctx, key)
	if err != nil || data == nil {
		return nil, err
	}
	plain, err := k.unseal(data)
	if err != nil {
		logx.Warn("[clip-sync] item unreadable, skipped", "err", err)
		return nil, nil
	}
	var p itemPayload
	if err := unpack(plain, &p); err != nil || p.V != payloadVersion || p.FP == "" {
		return nil, nil
	}
	// An old encrypted item moved into shared/ is still legacy history.
	if strings.HasPrefix(key, sharedPrefix) && (!p.Shared || key != sharedPrefix+k.remoteName("item", p.FP)) {
		return nil, nil
	}
	switch p.Kind {
	case clipboard.KindText, clipboard.KindLink, clipboard.KindColor, clipboard.KindImage:
	default:
		return nil, nil
	}
	var png []byte
	if p.Kind == clipboard.KindImage {
		if p.Img == "" {
			return nil, nil
		}
		blob, err := r.Get(ctx, blobsPrefix+p.Img)
		if err != nil || blob == nil {
			return nil, err
		}
		if png, err = k.unseal(blob); err != nil {
			return nil, nil
		}
	}
	var reps []clipboard.Representation
	for _, rep := range p.Reps {
		if d := unb64(rep.D); d != nil {
			reps = append(reps, clipboard.Representation{ItemIndex: rep.I, UTI: rep.U, Data: d})
		}
	}
	srcID, srcName := "", ""
	if p.Src != nil {
		srcID, srcName = p.Src.ID, p.Src.Name
	}
	rec := clipboard.SyncRecord(p.Kind, p.Sub, p.Rich, p.FP, p.Text, p.HTML, p.URL, p.Color, p.W, p.H, png, reps, srcID, srcName, 0)
	return &clipboard.Incoming{Record: rec, CustomTitle: p.Title}, nil
}

// upload sends an item (and its image once); it reports "uploaded", "existing" or "skipped".
func upload(ctx context.Context, r *R2, k keys, it clipboard.Outgoing, maxImage int64) (string, string, error) {
	if it.Kind == clipboard.KindFile {
		return "skipped", "", nil
	}
	key := k.remoteName("item", it.Fingerprint)
	exists, err := r.Head(ctx, sharedPrefix+key)
	if err != nil {
		return "", "", err
	}
	if exists {
		return "existing", key, nil
	}
	img := ""
	if it.Kind == clipboard.KindImage {
		if it.ImagePath == "" || it.ImageHash == "" {
			return "skipped", "", nil
		}
		info, err := os.Stat(it.ImagePath)
		if err != nil || info.Size() <= 0 || info.Size() > maxImage {
			return "skipped", "", nil
		}
		img = k.remoteName("blob", it.ImageHash)
		has, err := r.Head(ctx, blobsPrefix+img)
		if err != nil {
			return "", "", err
		}
		if !has {
			data, err := os.ReadFile(it.ImagePath)
			if err != nil {
				return "skipped", "", nil
			}
			if err := r.Put(ctx, blobsPrefix+img, k.seal(data)); err != nil {
				return "", "", err
			}
		}
	}
	p := itemPayload{V: payloadVersion, Shared: true, FP: it.Fingerprint, Kind: it.Kind, Sub: it.SubKind, Rich: it.IsRich, Title: it.CustomTitle,
		Text: it.PlainText, HTML: it.HTML, URL: it.URL, Color: it.Color, W: it.ImageWidth, H: it.ImageHeight, Img: img,
		Reps: []repJSON{}}
	if it.SourceID != "" {
		p.Src = &srcJSON{ID: it.SourceID, Name: it.SourceName}
	}
	for _, rep := range it.Reps {
		if textUTIs[rep.UTI] || len(rep.Data) <= maxExtraRep {
			p.Reps = append(p.Reps, repJSON{I: rep.ItemIndex, U: rep.UTI, D: b64(rep.Data)})
		}
	}
	data, err := pack(p)
	if err != nil {
		return "", "", err
	}
	if err := r.Put(ctx, sharedPrefix+key, k.seal(data)); err != nil {
		return "", "", err
	}
	return "uploaded", key, nil
}

// PushResult is the result of uploading chosen items.
type PushResult struct {
	OK                          bool
	Uploaded, Existing, Skipped int
	ErrorCode                   string
}

// Push is the only path that writes clipboard data. It never enumerates local history.
func Push(ctx context.Context, o Options, ids []string) PushResult {
	res := PushResult{}
	outgoing := o.Store.SyncLoadOutgoing(ids)
	res.Skipped = len(ids) - len(outgoing)
	if len(outgoing) == 0 {
		res.OK = true
		return res
	}
	k, _, err := verify(ctx, o.Remote, o.Credentials, true)
	if err != nil {
		res.ErrorCode = asSyncError(err).Code
		return res
	}
	for _, it := range outgoing {
		st, key, err := upload(ctx, o.Remote, k, it, o.MaxImage)
		if err != nil {
			res.ErrorCode = asSyncError(err).Code
			return res
		}
		switch st {
		case "uploaded", "existing":
			if st == "uploaded" {
				res.Uploaded++
			} else {
				res.Existing++
			}
			o.Store.SyncMarkUploaded(it.ID, key)
		case "skipped":
			res.Skipped++
		}
	}
	res.OK = true
	logx.Info("[clip-sync] push items", "ids", len(ids), "uploaded", res.Uploaded, "existing", res.Existing, "skipped", res.Skipped)
	return res
}
