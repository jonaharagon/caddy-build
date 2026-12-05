package certmagic_s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"go.uber.org/zap"
)

type listTransport struct {
	keys     []string
	modified map[string]time.Time
	fail     bool
}

func (tr listTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if tr.fail {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)), Request: r}, nil
	}
	q := r.URL.Query()
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	body := `<ListBucketResult><IsTruncated>false</IsTruncated>`
	seen := map[string]bool{}
	for _, key := range tr.keys {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		rest := strings.TrimPrefix(key, prefix)
		if i := strings.Index(rest, delimiter); delimiter != "" && i >= 0 {
			p := prefix + rest[:i+1]
			if !seen[p] {
				body += fmt.Sprintf("<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", p)
				seen[p] = true
			}
		} else {
			body += fmt.Sprintf("<Contents><Key>%s</Key><LastModified>%s</LastModified></Contents>", key, tr.modified[key].UTC().Format(time.RFC3339Nano))
		}
	}
	body += `</ListBucketResult>`
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestList(t *testing.T) {
	for _, namespace := range []string{"", "certmagic", "certmagic/", "nested/certmagic"} {
		for _, recursive := range []bool{false, true} {
			for _, prefix := range []string{"ech/configs", "ech/configs/", ""} {
				t.Run(fmt.Sprintf("%s/%s/%v", namespace, prefix, recursive), func(t *testing.T) {
					s := &S3{Prefix: namespace, Bucket: "test-bucket"}
					relative := []string{"ech/configs/151/config.bin", "ech/configs/151/key.bin", "ech/configs/170/key.bin", "ech/configs-old/other.bin"}
					var objects []string
					for _, key := range relative {
						objects = append(objects, s.KeyPrefix(key))
					}
					client, err := minio.New("s3.example.test", &minio.Options{Region: "us-east-1", Transport: listTransport{keys: objects}})
					if err != nil {
						t.Fatal(err)
					}
					s.client = client
					got, err := s.List(context.Background(), prefix, recursive)
					if err != nil {
						t.Fatal(err)
					}
					want := []string{"ech/configs/151", "ech/configs/170"}
					if recursive {
						want = relative[:3]
					}
					if prefix == "" {
						if recursive {
							want = relative
						} else {
							want = []string{"ech"}
						}
					}
					sort.Strings(got)
					sort.Strings(want)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("got %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// fakeBucket adds object PUT, HEAD and DELETE on top of listTransport.
// It maps each key to its last-modified time.
type fakeBucket struct {
	mu      sync.Mutex
	objects map[string]time.Time
}

func (b *fakeBucket) RoundTrip(r *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
	status := 0
	switch r.Method {
	case http.MethodPut:
		b.objects[key] = time.Now()
		status = 200
	case http.MethodDelete:
		delete(b.objects, key)
		status = 204
	case http.MethodHead:
		status = 404
		if _, ok := b.objects[key]; ok {
			status = 200
		}
	case http.MethodGet:
		if key != "" { // an object read; a GET on the bucket itself is a listing
			status, body := 404, `<Error><Code>NoSuchKey</Code></Error>`
			if _, ok := b.objects[key]; ok {
				status, body = 200, "value of "+key
			}
			return &http.Response{StatusCode: status, ContentLength: int64(len(body)), Header: http.Header{"Last-Modified": {"Mon, 02 Jan 2006 15:04:05 GMT"}, "Content-Length": {strconv.Itoa(len(body))}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
		fallthrough
	default:
		return listTransport{keys: slices.Sorted(maps.Keys(b.objects)), modified: b.objects}.RoundTrip(r)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Last-Modified": {"Mon, 02 Jan 2006 15:04:05 GMT"}}, Body: http.NoBody, Request: r}, nil
}

func (b *fakeBucket) keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Sorted(maps.Keys(b.objects))
}

// storage returns a new S3 instance on the bucket, like one more Caddy server.
func (b *fakeBucket) storage(t *testing.T) *S3 {
	client, err := minio.New("s3.example.test", &minio.Options{Region: "us-east-1", Transport: b})
	if err != nil {
		t.Fatal(err)
	}
	return &S3{client: client, logger: zap.NewNop(), Bucket: "test-bucket", Prefix: "certmagic"}
}

func init() {
	lockPoll, lockFresh, lockStale = 2*time.Millisecond, 50*time.Millisecond, 5*time.Second
}

func TestLockExcludesOtherServers(t *testing.T) {
	bucket := &fakeBucket{objects: map[string]time.Time{}}
	var holders, overlaps atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		s := bucket.storage(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 3 {
				if err := s.Lock(context.Background(), "ech_storage"); err != nil {
					t.Error(err)
					return
				}
				if holders.Add(1) != 1 {
					overlaps.Add(1)
				}
				time.Sleep(time.Millisecond)
				holders.Add(-1)
				if err := s.Unlock(context.Background(), "ech_storage"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if overlaps.Load() != 0 {
		t.Fatalf("two servers held the lock at once, %d times", overlaps.Load())
	}
	if left := bucket.keys(); len(left) != 0 {
		t.Fatalf("lock markers left behind: %q", left)
	}
}

func TestLockLifecycle(t *testing.T) {
	// A marker from a server that died an hour ago must not block anyone.
	dead := "certmagic/locks/ech_storage/dead"
	bucket := &fakeBucket{objects: map[string]time.Time{dead: time.Now().Add(-time.Hour)}}
	a, b := bucket.storage(t), bucket.storage(t)
	ctx := context.Background()

	if err := a.Lock(ctx, "ech_storage"); err != nil {
		t.Fatal(err)
	}
	held := bucket.keys()
	if len(held) != 1 || held[0] == dead {
		t.Fatalf("want only the holder's marker, got %q", held)
	}

	// A second server must wait, give up when its context ends, and leave nothing.
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := b.Lock(short, "ech_storage"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Lock returned %v, want deadline exceeded", err)
	}
	if got := bucket.keys(); !reflect.DeepEqual(got, held) {
		t.Fatalf("waiter changed the lock directory: %q, want %q", got, held)
	}

	// The holder keeps its marker fresh, so it never looks dead.
	bucket.mu.Lock()
	before := bucket.objects[held[0]]
	bucket.mu.Unlock()
	time.Sleep(3 * lockFresh)
	bucket.mu.Lock()
	after := bucket.objects[held[0]]
	bucket.mu.Unlock()
	if !after.After(before) {
		t.Fatal("held lock was not refreshed")
	}

	if err := a.Unlock(ctx, "ech_storage"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * lockFresh)
	if left := bucket.keys(); len(left) != 0 {
		t.Fatalf("markers left after Unlock: %q", left)
	}
	if err := b.Lock(ctx, "ech_storage"); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	bucket := &fakeBucket{objects: map[string]time.Time{"certmagic/ech/configs/151/key.bin": time.Now()}}
	s := bucket.storage(t)
	ctx := context.Background()

	value, err := s.Load(ctx, "ech/configs/151/key.bin")
	if err != nil || string(value) != "value of certmagic/ech/configs/151/key.bin" {
		t.Fatalf("Load of a present key returned %q, %v", value, err)
	}
	// A missing file and a directory are both "not exist", which callers rely on.
	for _, key := range []string{"ech/configs/151/meta.json", "ech/configs/151"} {
		if _, err := s.Load(ctx, key); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Load(%q) returned %v, want fs.ErrNotExist", key, err)
		}
	}
	// A failing bucket is an error, never "not exist".
	down, err := minio.New("s3.example.test", &minio.Options{Region: "us-east-1", Transport: listTransport{fail: true}})
	if err != nil {
		t.Fatal(err)
	}
	s.client = down
	if _, err := s.Load(ctx, "ech/configs/151/key.bin"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load from a failing bucket returned %v, want a real error", err)
	}
}

func TestDeleteAndExistsDirectory(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	bucket := &fakeBucket{objects: map[string]time.Time{
		"certmagic/ech/configs/151/config.bin": old,
		"certmagic/ech/configs/151/key.bin":    old,
		"certmagic/ech/configs/170/key.bin":    time.Now(), // another server is still writing this one
	}}
	s := bucket.storage(t)
	ctx := context.Background()

	if !s.Exists(ctx, "ech/configs/151") || !s.Exists(ctx, "ech/configs/151/key.bin") || s.Exists(ctx, "ech/configs/15") {
		t.Fatal("Exists is wrong for a directory, a file, or a partial name")
	}
	if err := s.Delete(ctx, "ech/configs/151"); err != nil {
		t.Fatal(err)
	}
	if s.Exists(ctx, "ech/configs/151") {
		t.Fatal("directory still exists after Delete")
	}
	want := []string{"certmagic/ech/configs/170/key.bin"}
	if got := bucket.keys(); !reflect.DeepEqual(got, want) {
		t.Fatalf("left in bucket: %q, want %q", got, want)
	}
	if err := s.Delete(ctx, "ech/configs/170"); err != nil || !reflect.DeepEqual(bucket.keys(), want) {
		t.Fatalf("Delete must leave a directory with fresh objects alone (err %v, bucket %q)", err, bucket.keys())
	}
	if err := s.Delete(ctx, ""); err == nil || !reflect.DeepEqual(bucket.keys(), want) {
		t.Fatal("Delete with an empty key must fail and remove nothing")
	}
}

func TestListError(t *testing.T) {
	client, err := minio.New("s3.example.test", &minio.Options{Region: "us-east-1", Transport: listTransport{fail: true}})
	if err != nil {
		t.Fatal(err)
	}
	s := &S3{client: client, Bucket: "test-bucket", logger: zap.NewNop()}
	if _, err := s.List(context.Background(), "ech/configs", false); err == nil {
		t.Fatal("listing error was swallowed")
	}
	// An ECH config ID that could not be checked must not look free.
	if !s.Exists(context.Background(), "ech/configs/151") {
		t.Fatal("Exists reported a key as missing when listing failed")
	}
}
