package otlp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

const headerSize = 5

// One route byte and a little-endian length precede each uncompressed
// protobuf request. Never retain HTTP headers or an upload destination.
var routes = []string{"/v1/logs", "/v1/traces", "/v1/metrics"}

func preserve(w io.Writer, path string, body []byte) error {
	var header [headerSize]byte
	for i, route := range routes {
		if route == path {
			header[0] = byte(i + 1)
		}
	}
	if header[0] == 0 {
		return errors.New("unknown OTLP route")
	}
	binary.LittleEndian.PutUint32(header[1:], uint32(len(body)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// RFC 9110 field names are tokens. Only horizontal tabs are allowed
// among the ASCII control characters in a field value.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

// Replay stops at the first uncertain result. Retrying a partially delivered
// run can duplicate data. Redirects must never carry credentials elsewhere.
func Replay(ctx context.Context, r io.Reader, endpoint, headers string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || strings.ContainsAny(endpoint, "?#") {
		return errors.New("expected an HTTP(S) collector base URL without credentials or query")
	}
	h := make(http.Header)
	if headers != "" {
		for pair := range strings.SplitSeq(strings.TrimSuffix(strings.TrimSpace(headers), ","), ",") {
			key, value, ok := strings.Cut(pair, "=")
			v, err := url.PathUnescape(value)
			key = strings.TrimSpace(key)
			if !ok || err != nil || !headerName.MatchString(key) || strings.IndexFunc(v, func(r rune) bool {
				return r < ' ' && r != '\t' || r == 127
			}) >= 0 {
				return errors.New("invalid OTLP headers")
			}
			if strings.EqualFold(key, "Content-Encoding") && !strings.EqualFold(v, "identity") {
				return errors.New("submit sends uncompressed OTLP, remove Content-Encoding")
			}
			h.Set(key, v)
		}
	}
	h.Set("Content-Type", "application/x-protobuf")
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	reader := bufio.NewReader(r)
	for i := 1; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var header [headerSize]byte
		_, err := io.ReadFull(reader, header[:])
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		route, n := int(header[0]), binary.LittleEndian.Uint32(header[1:])
		if route < 1 || route > len(routes) || n > requestLimit {
			return fmt.Errorf("invalid OTLP batch %d", i)
		}
		body := make([]byte, n)
		if _, err = io.ReadFull(reader, body); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(endpoint, "/")+routes[route-1], bytes.NewReader(body))
		if err != nil {
			return errors.New("invalid collector URL")
		}
		req.Header = h.Clone()
		res, err := client.Do(req)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("batch %d: collector timed out", i)
			}
			return fmt.Errorf("batch %d: collector request failed", i)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, requestLimit+1))
		closeErr := res.Body.Close()
		if res.StatusCode != 200 {
			return errors.Join(fmt.Errorf("batch %d: HTTP %d", i, res.StatusCode), err, closeErr)
		}
		if err = errors.Join(err, closeErr); err != nil {
			return err
		}
		if len(data) > requestLimit {
			return errors.New("oversized OTLP response")
		}
		if err = checkResponse(data); err != nil {
			return fmt.Errorf("batch %d: %w", i, err)
		}
	}
}

// Export responses for all three signals have partial_success at field 1,
// whose first field counts rejected records. Warnings alone are successful.
func checkResponse(data []byte) error {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		if num == 1 {
			partial, n := protowire.ConsumeBytes(data)
			if typ != protowire.BytesType || n < 0 {
				return errors.New("invalid OTLP response")
			}
			for len(partial) > 0 {
				field, t, k := protowire.ConsumeTag(partial)
				if k < 0 {
					return protowire.ParseError(k)
				}
				partial = partial[k:]
				if field == 1 {
					count, v := protowire.ConsumeVarint(partial)
					if t != protowire.VarintType || v < 0 {
						return errors.New("invalid partial success")
					}
					if count > 0 {
						return fmt.Errorf("collector rejected %d records", count)
					}
				}
				k = protowire.ConsumeFieldValue(field, t, partial)
				if k < 0 {
					return protowire.ParseError(k)
				}
				partial = partial[k:]
			}
		}
		n = protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
	}
	return nil
}
