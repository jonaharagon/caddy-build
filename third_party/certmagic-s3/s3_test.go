package certmagic_s3

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
)

type listTransport struct {
	keys []string
	fail bool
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
			body += fmt.Sprintf("<Contents><Key>%s</Key></Contents>", key)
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
func TestListError(t *testing.T) {
	client, err := minio.New("s3.example.test", &minio.Options{Region: "us-east-1", Transport: listTransport{fail: true}})
	if err != nil {
		t.Fatal(err)
	}
	s := &S3{client: client, Bucket: "test-bucket"}
	if _, err := s.List(context.Background(), "ech/configs", false); err == nil {
		t.Fatal("listing error was swallowed")
	}
}
