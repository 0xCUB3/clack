package core

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/some-du6e/clack/internal/slack"
)

// MaxFetch bounds a single Fetch (bytes are held in memory).
const MaxFetch = 64 << 20

// Fetch downloads a Slack URL. Only https slack.com and its subdomains
// (files.slack.com thumbnails and downloads) get the session cookie, via
// slack.Client.Download; Slack's CDNs (slack-edge.com avatars and emoji,
// slack-imgs.com) are fetched with no credentials. Anything else, such as a
// remote file's url_private on the sender's own host, is refused.
// Results are kept in a memory-only LRU (fileCacheBytes, swept of what
// nothing asked for in fileIdle) and never written to disk; concurrent
// requests for the same URL share one download.
func (a *App) Fetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	authed := a.C.CredentialsOK(rawURL)
	if !authed && !slack.PublicFetchURL(rawURL) {
		return nil, "", fmt.Errorf("core: Fetch refuses %q", slack.Redact(rawURL))
	}
	if e, ok := a.files.get(rawURL); ok {
		return e.data, e.mime, nil
	}
	var data []byte
	var mime string
	err := a.once("f:"+rawURL, func() error {
		if e, ok := a.files.get(rawURL); ok {
			data, mime = e.data, e.mime
			return nil
		}
		var b []byte
		if authed {
			resp, err := a.C.Download(ctx, rawURL)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return slack.NewHTTPError(resp.StatusCode, fmt.Sprintf("core: Fetch: http %d", resp.StatusCode))
			}
			if b, err = io.ReadAll(io.LimitReader(resp.Body, MaxFetch+1)); err != nil {
				return err
			}
			if len(b) > MaxFetch {
				return fmt.Errorf("core: Fetch: file over %d MB: %w", MaxFetch>>20, slack.ErrTooLarge)
			}
			mime = resp.Header.Get("Content-Type")
		} else {
			var err error
			if b, mime, err = slack.GetNoCreds(ctx, rawURL, MaxFetch); err != nil {
				return err
			}
		}
		if mime == "" {
			mime = http.DetectContentType(b)
		}
		data = b
		a.files.put(rawURL, fileEntry{data: b, mime: mime})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if data == nil { // shared a concurrent download
		if e, ok := a.files.get(rawURL); ok {
			return e.data, e.mime, nil
		}
		return nil, "", errors.New("core: Fetch: download evicted")
	}
	return data, mime, nil
}

type fileEntry struct {
	data []byte
	mime string
}

// fileCache is a byte-bounded LRU (memory only).
type fileCache struct {
	mu    sync.Mutex
	max   int
	size  int
	order *list.List
	items map[string]*list.Element
}

type fileItem struct {
	key string
	fileEntry
	used time.Time // the last get or put (sweep)
}

// fileIdle: downloads nothing asked for in this long leave the cache
// (sweep, from core's eviction loop), as the image cache lets decoded
// images go after a minute: an idle client keeps what it showed lately.
const fileIdle = 5 * time.Minute

// sweep drops the entries last used before cutoff.
func (c *fileCache) sweep(cutoff time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.order.Back(); el != nil; {
		prev := el.Prev()
		if it := el.Value.(*fileItem); it.used.Before(cutoff) {
			c.order.Remove(el)
			delete(c.items, it.key)
			c.size -= len(it.data)
		} else {
			break // the list is in order of use: the rest are newer
		}
		el = prev
	}
}

// clear drops every cached download (used when a workspace moves to the background).
func (c *fileCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.items = map[string]*list.Element{}
	c.size = 0
}

func newFileCache(max int) *fileCache {
	return &fileCache{max: max, order: list.New(), items: map[string]*list.Element{}}
}

func (c *fileCache) get(k string) (fileEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.order.MoveToFront(el)
		it := el.Value.(*fileItem)
		it.used = time.Now()
		return it.fileEntry, true
	}
	return fileEntry{}, false
}

func (c *fileCache) put(k string, e fileEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(e.data) > c.max {
		return
	}
	if el, ok := c.items[k]; ok {
		c.size -= len(el.Value.(*fileItem).data)
		c.order.Remove(el)
	}
	c.items[k] = c.order.PushFront(&fileItem{key: k, fileEntry: e, used: time.Now()})
	c.size += len(e.data)
	for c.size > c.max {
		el := c.order.Back()
		it := el.Value.(*fileItem)
		c.order.Remove(el)
		delete(c.items, it.key)
		c.size -= len(it.data)
	}
}
