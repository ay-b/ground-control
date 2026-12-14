package web

import (
	"errors"
	"io"
)

// exactReader passes a body on and fails when it ends before want bytes or holds more than want.
type exactReader struct {
	r    io.Reader
	want int64
	got  int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.got >= e.want {
		var one [1]byte
		if n, _ := e.r.Read(one[:]); n > 0 {
			return 0, errors.New("the body is longer than its Content-Length")
		}
		return 0, io.EOF
	}
	if rest := e.want - e.got; int64(len(p)) > rest {
		p = p[:rest]
	}
	n, err := e.r.Read(p)
	e.got += int64(n)
	if err == io.EOF && e.got < e.want {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}
