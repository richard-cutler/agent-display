package cdp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
)

// MaxMessage is the largest CDP message accepted in either direction.
// A full-page screenshot of a large page is tens of MiB of base64.
const MaxMessage = 64 << 20

// maxMessage is MaxMessage, a variable so tests can lower it.
var maxMessage = MaxMessage

// pipeReader reads NUL-terminated messages from Chromium's fd 4.
type pipeReader struct {
	r *bufio.Reader
}

func newPipeReader(r io.Reader) *pipeReader {
	return &pipeReader{r: bufio.NewReaderSize(r, 64<<10)}
}

// next returns the next message without its NUL. It returns io.EOF at
// a clean end and io.ErrUnexpectedEOF when the pipe ends mid-message.
func (p *pipeReader) next() ([]byte, error) {
	var msg []byte
	for {
		chunk, err := p.r.ReadSlice(0)
		if len(msg)+len(chunk) > maxMessage+1 {
			return nil, fmt.Errorf("a CDP message from the browser is over %d bytes", maxMessage)
		}
		switch {
		case err == nil:
			if msg == nil {
				return bytes.Clone(chunk[:len(chunk)-1]), nil
			}
			return append(msg, chunk[:len(chunk)-1]...), nil
		case errors.Is(err, bufio.ErrBufferFull):
			msg = append(msg, chunk...)
		case errors.Is(err, io.EOF):
			if len(msg)+len(chunk) == 0 {
				return nil, io.EOF
			}
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// pipeWriter writes NUL-terminated messages to Chromium's fd 3. It is
// safe for concurrent use.
type pipeWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (p *pipeWriter) send(msg []byte) error {
	if bytes.IndexByte(msg, 0) >= 0 {
		return errors.New("a CDP message must not contain a NUL byte")
	}
	if len(msg) > maxMessage {
		return fmt.Errorf("a CDP message is over %d bytes", maxMessage)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	buf := make([]byte, len(msg)+1)
	copy(buf, msg)
	_, err := p.w.Write(buf)
	return err
}
