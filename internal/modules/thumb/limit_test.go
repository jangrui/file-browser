package thumb

import (
	"errors"
	"image"
	"io"
	"net/http"
	"strings"
	"testing"

	"filebrowser/internal/core/errs"
)

func TestRenderLimitsConcurrentDecodesAndReleasesSlots(t *testing.T) {
	m := New().(*Module)
	started := make(chan struct{}, maxConcurrentDecodes)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	failure := errors.New("injected decode failure")
	f := format{
		decodeConfig: func(io.Reader) (image.Config, error) {
			return image.Config{Width: 1, Height: 1}, nil
		},
	}
	blocked := f
	unblock := release
	blocked.decode = func(io.Reader) (image.Image, error) {
		started <- struct{}{}
		<-unblock
		return nil, failure
	}
	open := func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("input")), nil
	}
	done := make(chan error, maxConcurrentDecodes)
	for range maxConcurrentDecodes {
		go func() {
			_, err := m.render(blocked, 5, minSize, open)
			done <- err
		}()
	}
	for range maxConcurrentDecodes {
		<-started
	}
	if _, err := m.render(f, 5, minSize, func() (io.ReadCloser, error) {
		t.Fatal("busy renderer should reject before opening the source")
		return nil, nil
	}); errs.StatusOf(err) != http.StatusServiceUnavailable {
		t.Fatalf("busy render = %v", err)
	}
	close(release)
	release = nil
	for range maxConcurrentDecodes {
		if err := <-done; !errs.IsCode(err, errs.CodeBadRequest) {
			t.Fatalf("failed render = %v", err)
		}
	}
	f.decode = func(io.Reader) (image.Image, error) {
		return image.NewNRGBA(image.Rect(0, 0, 1, 1)), nil
	}
	if rendered, err := m.render(f, 5, minSize, open); err != nil || rendered.Len() == 0 {
		t.Fatalf("rendering after failed decodes: %v", err)
	}
}
