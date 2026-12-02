package converter

import (
	"bufio"
	"bytes"
	"strings"
)

// readSSEEvent 只返回由空行结束的完整事件；EOF 不隐式补齐事件。
// 终态也经过同一边界，避免转换器先关闭源流而观测器尚未解析最终用量。
func readSSEEvent(reader *bufio.Reader) (eventType, data string, err error) {
	var lines []string
	afterCR := false
	for {
		line, err := readSSELine(reader, &afterCR)
		if err != nil {
			return "", "", err
		}
		if line == "" {
			if len(lines) > 0 {
				return eventType, strings.Join(lines, "\n"), nil
			}
			eventType = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			eventType = value
		case "data":
			lines = append(lines, value)
		}
	}
}

func readSSELine(reader *bufio.Reader, afterCR *bool) (string, error) {
	var partial strings.Builder
	for {
		first, err := reader.Peek(1)
		if err != nil {
			return "", err
		}
		if *afterCR {
			*afterCR = false
			if first[0] == '\n' {
				_, _ = reader.Discard(1)
				continue
			}
		}
		buffer, _ := reader.Peek(reader.Buffered())
		if end := bytes.IndexAny(buffer, "\r\n"); end >= 0 {
			*afterCR = buffer[end] == '\r'
			line := ""
			if partial.Len() == 0 {
				line = string(buffer[:end])
			} else {
				partial.Write(buffer[:end])
				line = partial.String()
			}
			_, _ = reader.Discard(end + 1)
			return line, nil
		}
		partial.Write(buffer)
		_, _ = reader.Discard(len(buffer))
	}
}
