package httpapi

import (
	"io"
	"net/http"
	"time"
)

// World transfers can take hours. Bound each blocked network operation
// without imposing a time limit on a whole upload or a quiet log follower.
const streamTimeout = 2 * time.Minute

type requestBody struct {
	io.ReadCloser
	rc *http.ResponseController
}

func (b requestBody) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(streamTimeout))
	return b.ReadCloser.Read(p)
}

type streamWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w streamWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(streamTimeout))
	return w.ResponseWriter.Write(p)
}

func (w streamWriter) FlushError() error {
	_ = w.rc.SetWriteDeadline(time.Now().Add(streamTimeout))
	err := w.rc.Flush()
	// The next log line may arrive much later.
	_ = w.rc.SetWriteDeadline(time.Time{})
	return err
}
