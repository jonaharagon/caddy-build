package certmagic_s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/certmagic"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"go.uber.org/zap"
)

var (
	// implementing these interfaces
	_ caddy.Module          = (*S3)(nil)
	_ certmagic.Storage     = (*S3)(nil)
	_ certmagic.Locker      = (*S3)(nil)
	_ caddy.Provisioner     = (*S3)(nil)
	_ caddyfile.Unmarshaler = (*S3)(nil)
)

func init() {
	caddy.RegisterModule(&S3{})
}

type S3 struct {
	logger *zap.Logger
	client *minio.Client

	locksMu sync.Mutex
	locks   map[string]*heldLock // locks this instance holds, by name

	// S3 configuration
	Host           string `json:"host"`
	Bucket         string `json:"bucket"`
	AccessID       string `json:"access_id"`
	SecretKey      string `json:"secret_key"`
	Prefix         string `json:"prefix,omitempty"`
	Insecure       bool   `json:"insecure"`
	UseIamProvider bool   `json:"use_iam_provider"`
}

func (s3 *S3) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {

		key := d.Val()

		var value string
		if !d.Args(&value) {
			continue
		}

		switch key {
		case "host":
			s3.Host = value
			err := validateHost(s3.Host)
			if err != nil {
				return d.Err("Invalid usage of host in s3-storage config: " + err.Error())
			}
		case "bucket":
			s3.Bucket = value
		case "access_id":
			s3.AccessID = value
		case "secret_key":
			s3.SecretKey = value
		case "prefix":
			s3.Prefix = value
		case "insecure":
			insecure, err := strconv.ParseBool(value)
			if err != nil {
				return d.Err("Invalid usage of insecure in s3-storage config: " + err.Error())
			}
			s3.Insecure = insecure
		case "use_iam_provider":
			boolValue, err := strconv.ParseBool(value)
			if err != nil {
				return d.Err("Invalid usage of use_iam_provider in s3-storage config: " + err.Error())
			}
			s3.UseIamProvider = boolValue
		}

	}

	return nil
}

func (s3 *S3) Provision(ctx caddy.Context) error {
	repl := caddy.NewReplacer()

	s3.Host = repl.ReplaceKnown(s3.Host, "")
	s3.Bucket = repl.ReplaceKnown(s3.Bucket, "")
	s3.AccessID = repl.ReplaceKnown(s3.AccessID, "")
	s3.SecretKey = repl.ReplaceKnown(s3.SecretKey, "")
	s3.Prefix = repl.ReplaceKnown(s3.Prefix, "")

	s3.logger = ctx.Logger(s3)

	// Load Environment
	if s3.Host == "" {
		s3.Host = os.Getenv("S3_HOST")
	}

	err := validateHost(s3.Host)
	if err != nil {
		return err
	}

	if !s3.UseIamProvider {
		boolVal := os.Getenv("S3_USE_IAM_PROVIDER")
		if boolVal != "" {
			s3.UseIamProvider, err = strconv.ParseBool(boolVal)

			if err != nil {
				s3.UseIamProvider = false // default value
			}
		}
	}

	if s3.Bucket == "" {
		s3.Bucket = os.Getenv("S3_BUCKET")
		if s3.Bucket == "" {
			return errors.New("bucket is empty")
		}
	}

	if s3.AccessID == "" {
		s3.AccessID = os.Getenv("S3_ACCESS_ID")
		if s3.AccessID == "" && !s3.UseIamProvider {
			return errors.New("access_id is empty and use_iam_provider is false")
		}
	}

	if s3.SecretKey == "" {
		s3.SecretKey = os.Getenv("S3_SECRET_KEY")
		if s3.SecretKey == "" && !s3.UseIamProvider {
			return errors.New("secret_key is empty and use_iam_provider is false")
		}
	}

	if s3.Prefix == "" {
		s3.Prefix = os.Getenv("S3_PREFIX")
	}

	if !s3.Insecure {
		insecure := os.Getenv("S3_INSECURE")
		if insecure != "" {
			s3.Insecure, err = strconv.ParseBool(insecure)

			if err != nil {
				s3.Insecure = false // default value
			}
		}
	}
	secure := !s3.Insecure

	var creds *credentials.Credentials
	if s3.UseIamProvider {
		s3.logger.Info("using iam aws provider for credentials")
		creds = credentials.NewIAM("")
	} else {
		s3.logger.Info("using secret_key and access_id for credentials")
		creds = credentials.NewStaticV4(s3.AccessID, s3.SecretKey, "")
	}

	// S3 Client
	client, err := minio.New(s3.Host, &minio.Options{
		Creds:  creds,
		Secure: secure,
	})
	if err != nil {
		return err
	}

	s3.client = client
	return nil
}

func (*S3) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID: "caddy.storage.s3",
		New: func() caddy.Module {
			return &S3{}
		},
	}
}

func (s3 *S3) CertMagicStorage() (certmagic.Storage, error) {
	return s3, nil
}

// Timings for locks and directory deletes. Variables so tests can shorten them.
var (
	lockPoll    = 250 * time.Millisecond // first wait before retrying; doubles up to 8x
	lockFresh   = 10 * time.Second       // how often a held lock is rewritten
	lockStale   = time.Minute            // a lock not rewritten for this long is dead
	deleteGrace = 5 * time.Minute        // directories with newer objects are not deleted
)

type heldLock struct {
	key  string // storage-relative key of the marker object
	stop context.CancelFunc
	done chan struct{}
}

// Lock takes the named lock across all servers that share this bucket and prefix.
//
// S3 has no atomic "create if absent" that Garage documents, so each contender
// writes its own marker object and then lists the lock directory. It holds the
// lock only if no other live marker is there; otherwise it removes its marker
// and retries. Two contenders cannot both see an empty directory as long as a
// finished write is visible to every later listing (read-after-write, which
// Garage guarantees in its default "consistent" mode).
//
// There are no fencing tokens: a holder that stalls for longer than lockStale
// can lose the lock without knowing.
func (s3 *S3) Lock(ctx context.Context, name string) error {
	dir := path.Join("locks", certmagic.StorageKeys.Safe(name))
	mine := path.Join(dir, fmt.Sprintf("%016x", rand.Uint64()))

	// shortcut: waiters poll with 3 requests per try, slowing to one try per
	// 8*lockPoll (2s). Fine for tens of servers; use a notify mechanism beyond that.
	for wait := lockPoll; ; wait = min(wait*2, 8*lockPoll) {
		alone, err := s3.tryLock(ctx, dir, mine)
		if err != nil {
			return err
		}
		if alone {
			keepCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
			held := &heldLock{key: mine, stop: stop, done: make(chan struct{})}
			go s3.keepLockFresh(keepCtx, held)

			s3.locksMu.Lock()
			if s3.locks == nil {
				s3.locks = map[string]*heldLock{}
			}
			s3.locks[name] = held
			s3.locksMu.Unlock()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait/2 + rand.N(wait)): // jitter so contenders do not retry in step
		}
	}
}

// tryLock writes the marker and reports whether it is the only live one.
// If it is not, or on error, the marker is removed again.
func (s3 *S3) tryLock(ctx context.Context, dir, mine string) (bool, error) {
	err := s3.Store(ctx, mine, nil)
	var objects []minio.ObjectInfo
	if err == nil {
		objects, err = s3.listObjects(ctx, dir, true)
	}
	if err == nil {
		// Age is measured against our own fresh marker, so only the S3
		// server's clock is used, never this host's.
		var own time.Time
		for _, object := range objects {
			if object.Key == s3.KeyPrefix(mine) {
				own = object.LastModified
			}
		}
		alone := !own.IsZero()
		for _, object := range objects {
			if object.Key == s3.KeyPrefix(mine) {
				continue
			}
			if !own.IsZero() && own.Sub(object.LastModified) > lockStale {
				// Its holder died without unlocking.
				_ = s3.client.RemoveObject(ctx, s3.Bucket, object.Key, minio.RemoveObjectOptions{})
				continue
			}
			alone = false
		}
		if alone {
			return true, nil
		}
	}
	// Withdraw the marker even if ctx is done, so it does not block others.
	rmErr := s3.client.RemoveObject(context.WithoutCancel(ctx), s3.Bucket, s3.KeyPrefix(mine), minio.RemoveObjectOptions{})
	if err == nil {
		err = rmErr
	}
	return false, err
}

func (s3 *S3) keepLockFresh(ctx context.Context, held *heldLock) {
	defer close(held.done)
	ticker := time.NewTicker(lockFresh)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s3.Store(ctx, held.key, nil); err != nil && ctx.Err() == nil {
				s3.logger.Warn("could not refresh storage lock", zap.String("key", held.key), zap.Error(err))
			}
		}
	}
}

func (s3 *S3) Unlock(ctx context.Context, name string) error {
	s3.locksMu.Lock()
	held := s3.locks[name]
	delete(s3.locks, name)
	s3.locksMu.Unlock()
	if held == nil {
		return nil
	}
	held.stop()
	<-held.done // no refresh may land after the marker is removed
	return s3.client.RemoveObject(ctx, s3.Bucket, s3.KeyPrefix(held.key), minio.RemoveObjectOptions{})
}

func (s3 *S3) Store(ctx context.Context, key string, value []byte) error {
	key = s3.KeyPrefix(key)
	length := int64(len(value))

	s3.logger.Debug(fmt.Sprintf("Store: %s, %d bytes", key, length))

	_, err := s3.client.PutObject(ctx, s3.Bucket, key, bytes.NewReader(value), length, minio.PutObjectOptions{})

	return err
}

func (s3 *S3) Load(ctx context.Context, key string) ([]byte, error) {
	key = s3.KeyPrefix(key)

	s3.logger.Debug(fmt.Sprintf("Load key: %s", key))

	object, err := s3.client.GetObject(ctx, s3.Bucket, key, minio.GetObjectOptions{})

	if err != nil {
		return nil, err
	}

	defer object.Close()

	value, err := io.ReadAll(object)
	// Only a real "no such key" answer is "not exist"; callers treat any
	// other error as a failure, not as a missing key.
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil, fs.ErrNotExist
	}
	return value, err
}

func (s3 *S3) Delete(ctx context.Context, key string) error {
	// An empty key would remove everything under the prefix, or the whole bucket.
	if path.Join(key) == "" {
		return errors.New("refusing to delete an empty key")
	}

	s3.logger.Debug(fmt.Sprintf("Delete key: %s", s3.KeyPrefix(key)))

	// S3 has no directories: a directory key is every object under it.
	children, err := s3.listObjects(ctx, key, true)
	if err != nil {
		return err
	}
	for _, child := range children {
		if time.Since(child.LastModified) < deleteGrace {
			// Another server may still be writing this directory, for example a
			// new ECH config. Report success so the caller carries on; a later
			// cleanup removes the directory if it really is broken.
			s3.logger.Warn("not deleting a directory with recently written objects", zap.String("key", s3.KeyPrefix(key)))
			return nil
		}
	}
	for _, child := range children {
		if err := s3.client.RemoveObject(ctx, s3.Bucket, child.Key, minio.RemoveObjectOptions{}); err != nil {
			return err
		}
	}
	return s3.client.RemoveObject(ctx, s3.Bucket, s3.KeyPrefix(key), minio.RemoveObjectOptions{})
}

func (s3 *S3) Exists(ctx context.Context, key string) bool {
	relative := key
	key = s3.KeyPrefix(key)

	_, err := s3.client.StatObject(ctx, s3.Bucket, key, minio.StatObjectOptions{})

	exists := err == nil
	if !exists {
		// A directory key exists when any object is under it. If listing fails,
		// say it exists: ECH must not reuse a config ID it could not check.
		children, err := s3.List(ctx, relative, false)
		if err != nil {
			s3.logger.Warn("could not list key; treating it as existing", zap.String("key", key), zap.Error(err))
		}
		exists = err != nil || len(children) > 0
	}

	s3.logger.Debug(fmt.Sprintf("Check exists: %s, %t", key, exists))

	return exists
}

func (s3 *S3) List(ctx context.Context, prefix string, recursive bool) ([]string, error) {
	root := strings.TrimSuffix(s3.KeyPrefix(""), "/")
	if root == "." {
		root = ""
	}
	if root != "" {
		root += "/"
	}
	objects, err := s3.listObjects(ctx, prefix, recursive)
	if err != nil {
		return nil, err
	}

	var keys []string
	for _, object := range objects {
		keys = append(keys, strings.TrimSuffix(strings.TrimPrefix(object.Key, root), "/"))
	}
	return keys, nil
}

// listObjects returns the objects under a storage-relative directory key,
// with their full bucket keys.
func (s3 *S3) listObjects(ctx context.Context, prefix string, recursive bool) ([]minio.ObjectInfo, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	fullPrefix := s3.KeyPrefix(prefix)
	if fullPrefix == "." {
		fullPrefix = ""
	}
	// S3 needs the directory boundary to list children instead of the directory itself.
	if fullPrefix != "" {
		fullPrefix += "/"
	}
	var objects []minio.ObjectInfo
	for object := range s3.client.ListObjects(ctx, s3.Bucket, minio.ListObjectsOptions{
		Prefix:    fullPrefix,
		Recursive: recursive,
	}) {
		if object.Err != nil {
			return nil, object.Err
		}
		if object.Key != fullPrefix {
			objects = append(objects, object)
		}
	}

	return objects, nil
}

func (s3 *S3) Stat(ctx context.Context, key string) (certmagic.KeyInfo, error) {
	key = s3.KeyPrefix(key)

	object, err := s3.client.StatObject(ctx, s3.Bucket, key, minio.StatObjectOptions{})

	if err != nil {
		s3.logger.Error(fmt.Sprintf("Stat key: %s, error: %v", key, err))

		return certmagic.KeyInfo{}, nil
	}

	s3.logger.Debug(fmt.Sprintf("Stat key: %s, size: %d bytes", key, object.Size))

	return certmagic.KeyInfo{
		Key:        object.Key,
		Modified:   object.LastModified,
		Size:       object.Size,
		IsTerminal: strings.HasSuffix(object.Key, "/"),
	}, err
}

func (s3 *S3) KeyPrefix(key string) string {
	return path.Join(s3.Prefix, key)
}
func (s3 *S3) CutKeyPrefix(key string) string {
	cutted, _ := strings.CutPrefix(key, s3.Prefix)
	return cutted
}

func (s3 *S3) String() string {
	return fmt.Sprintf("S3 Storage Host: %s, Bucket: %s, Prefix: %s", s3.Host, s3.Bucket, s3.Prefix)
}

func validateHost(h string) error {
	x, _, err := net.SplitHostPort(h)
	if err == nil && x != "" {
		h = x
	}
	u, err := url.Parse(h)
	if err != nil {
		return fmt.Errorf("invalid host: must be a hostname: %w", err)
	}
	if u.Scheme != "" {
		return errors.New("host must not contain a scheme prefix like https://")
	}
	return nil
}
