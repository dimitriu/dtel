package otlp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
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

// Replay sends original batches in order starting at fromBatch (one-based).
// Redirects must never carry credentials elsewhere.
func Replay(ctx context.Context, r io.Reader, endpoint, headers string, fromBatch int) error {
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
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	reader := bufio.NewReader(r)
	for i := 1; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var header [headerSize]byte
		_, err := io.ReadFull(reader, header[:])
		if errors.Is(err, io.EOF) {
			if fromBatch > 1 && i <= fromBatch {
				return fmt.Errorf("--from-batch %d exceeds %d saved batches", fromBatch, i-1)
			}
			return nil
		}
		if err != nil {
			return err
		}
		route, n := int(header[0]), binary.LittleEndian.Uint32(header[1:])
		if route < 1 || route > len(routes) || n > requestLimit {
			return fmt.Errorf("invalid OTLP batch %d", i)
		}
		if i < fromBatch {
			if _, err := io.CopyN(io.Discard, reader, int64(n)); err != nil {
				return fmt.Errorf("skipping batch %d: %w", i, err)
			}
			continue
		}
		body := make([]byte, n)
		if _, err = io.ReadFull(reader, body); err != nil {
			return err
		}
		target := strings.TrimRight(endpoint, "/") + routes[route-1]
		if err := sendBatch(ctx, &client, target, h, body); err != nil {
			return fmt.Errorf("batch %d: %w", i, err)
		}
	}
}

const batchTimeout = 15 * time.Second

// A batch has one deadline across attempts. Only explicit retryable
// responses permit resending it. A lost response can mean delivery.
func sendBatch(ctx context.Context, client *http.Client, target string, headers http.Header, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
		if err != nil {
			return errors.New("invalid collector URL")
		}
		req.Header = headers.Clone()
		res, err := client.Do(req)
		if err != nil {
			return collectorError(err)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, requestLimit+1))
		if err = errors.Join(err, res.Body.Close()); err != nil {
			return collectorError(err)
		}
		if len(data) > requestLimit {
			return errors.New("oversized OTLP response")
		}
		switch res.StatusCode {
		case http.StatusOK:
			return checkResponse(data)
		case 408, 429, 502, 503, 504:
			delay := retryDelay(res.Header.Get("Retry-After"), attempt)
			if attempt >= 2 || delay >= time.Until(deadline) {
				return fmt.Errorf("HTTP %d", res.StatusCode)
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return collectorError(ctx.Err())
			}
		default:
			return fmt.Errorf("HTTP %d", res.StatusCode)
		}
	}
}

// Retry-After can be a delay in seconds or an absolute HTTP date.
func retryDelay(value string, attempt int) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		// Avoid duration overflow even for delays far beyond the deadline.
		return time.Duration(min(seconds, uint64(batchTimeout/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(at))
	}
	base := 250 * time.Millisecond << attempt
	return base + rand.N(base/2)
}

// Transport errors can contain the endpoint and untrusted response text.
func collectorError(err error) error {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("collector timed out")
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("collector connection refused")
	case errors.As(err, &dns):
		return errors.New("collector DNS lookup failed")
	case errors.As(err, &cert):
		return errors.New("collector TLS certificate verification failed")
	default:
		return errors.New("collector request failed")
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
						return fmt.Errorf("collector rejected records: %d", count)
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
