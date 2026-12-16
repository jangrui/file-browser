package s3fs

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/minio/minio-go/v7"

	"filebrowser/internal/vfs"
)

var errStreamingWriteAborted = errors.New("S3 streaming write aborted")

type streamingWriter struct {
	pipe    *io.PipeWriter
	done    chan error
	once    sync.Once
	closed  atomic.Bool
	written atomic.Int64
	err     error
}

func newStreamingWriter(ctx context.Context, api objectAPI, bucket, object, contentType string) *streamingWriter {
	reader, writer := io.Pipe()
	w := &streamingWriter{pipe: writer, done: make(chan error, 1)}
	go func() {
		defer reader.Close()
		_, err := api.PutObject(ctx, bucket, object, reader, -1, uploadOptions(ctx, contentType))
		if err != nil {
			_ = reader.CloseWithError(err)
		}
		w.done <- err
	}()
	return w
}

func (w *streamingWriter) Write(p []byte) (int, error) {
	if w.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	n, err := w.pipe.Write(p)
	w.written.Add(int64(n))
	if err != nil {
		return n, w.finish(err)
	}
	return n, nil
}

func (w *streamingWriter) Close() error {
	w.closed.Store(true)
	return w.finish(nil)
}

func (w *streamingWriter) Abort() error {
	w.closed.Store(true)
	err := w.finish(errStreamingWriteAborted)
	if errors.Is(err, errStreamingWriteAborted) {
		return nil
	}
	return err
}

func (w *streamingWriter) finish(closeErr error) error {
	w.once.Do(func() {
		_ = w.pipe.CloseWithError(closeErr)
		putErr := <-w.done
		if errors.Is(closeErr, errStreamingWriteAborted) && (putErr == nil || errors.Is(putErr, errStreamingWriteAborted)) {
			w.err = nil
			return
		}
		w.err = mapS3Error("写入对象", putErr)
	})
	return w.err
}

func uploadOptions(ctx context.Context, contentType string) minio.PutObjectOptions {
	opts := minio.PutObjectOptions{ContentType: contentType}
	if token := vfs.PublicationToken(ctx); token != "" {
		opts.UserMetadata = map[string]string{"Fb-Publication": token}
	}
	return opts
}
