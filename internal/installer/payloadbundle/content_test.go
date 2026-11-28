package payloadbundle

import (
	"context"
	"io"
	"math"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestReadContentSize(t *testing.T) {
	for _, test := range []struct {
		name       string
		size       int64
		wantUnread int
	}{
		{
			name:       "negative",
			size:       -1,
			wantUnread: len("payload"),
		},
		{
			name: "oversized claim",
			size: math.MaxInt64,
		},
		{
			name:       "trailing data",
			size:       3,
			wantUnread: len("oad"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := contentSource{strings.NewReader("payload")}
			_, err := ReadContent(context.Background(), source, ocispec.Descriptor{
				Digest: digest.FromString("payload"),
				Size:   test.size,
			})
			if err == nil {
				t.Fatal("accepted content that does not match its declared size")
			}
			if got := source.Len(); got != test.wantUnread {
				t.Errorf("unread bytes = %d, want %d", got, test.wantUnread)
			}
		})
	}

	data, err := ReadContent(context.Background(), contentSource{strings.NewReader("data")}, ocispec.Descriptor{
		Digest: digest.FromString("data"),
		Size:   4,
	})
	if err != nil || string(data) != "data" {
		t.Fatalf("valid content = %q, %v", data, err)
	}
}

type contentSource struct{ *strings.Reader }

func (source contentSource) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return io.NopCloser(source.Reader), nil
}
