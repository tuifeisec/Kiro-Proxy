package proxy

import "io"

const (
	requestBodyPreallocMin = 64 << 10
	requestBodyPreallocMax = 4 << 20
)

// readRequestBody keeps the limit+1 sentinel and only reserves the declared
// size after at least an eighth of it has been read.
func readRequestBody(body io.Reader, length, limit int64) ([]byte, error) {
	reader := io.LimitReader(body, limit+1)
	if length < requestBodyPreallocMin || length > requestBodyPreallocMax || length > limit {
		return io.ReadAll(reader)
	}

	buf := make([]byte, 0, 512)
	for {
		n, err := reader.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return buf, err
		}
		if len(buf) == cap(buf) {
			if int64(len(buf)) == limit+1 {
				return buf, nil
			}
			if int64(cap(buf)) > length {
				buf = append(buf, 0)[:len(buf)]
				continue
			}
			next := int64(cap(buf)) * 2
			if int64(len(buf))*8 >= length {
				next = length + 1
			}
			larger := make([]byte, len(buf), int(next))
			copy(larger, buf)
			buf = larger
		}
	}
}
