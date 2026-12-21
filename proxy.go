package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	log "github.com/sirupsen/logrus"
)

var (
	hookViewsRe         = regexp.MustCompile(`/Users/[^/]+/Views$`)
	hookHomeSectionsRe  = regexp.MustCompile(`(?i)/Users/[^/]+/HomeSections$`)
	hookSectionViewsRe  = regexp.MustCompile(`(?i)/Users/[^/]+/Sections/(?:smalllibrarytiles|librarytiles|librarybuttons|userviews)/Items$`)
	hookSectionLatestRe = regexp.MustCompile(`(?i)/Users/[^/]+/Sections/latestmedia_(\d+)/Items$`)
	hookLatestRe        = regexp.MustCompile(`/Users/[^/]+/Items/Latest$`)
	hookDetailsRe       = regexp.MustCompile(`/Users/[^/]+/Items$`)
	hookDetailIntroRe   = regexp.MustCompile(`/Users/[^/]+/Items/\d+$`)
	hookImageRe         = regexp.MustCompile(`/Items/(\d+)/Images/[Pp]rimary$`)
)

type ResponseHook struct {
	Pattern *regexp.Regexp
	Handler func(*http.Response) error
}

var responseHooks = []ResponseHook{
	{hookViewsRe, hookViews},
	{hookHomeSectionsRe, hookHomeSections},
	{hookSectionViewsRe, hookViews},
	{hookSectionLatestRe, hookSectionLatest},
	{hookLatestRe, hookLatest},
	{hookDetailsRe, hookDetails},
	{hookDetailIntroRe, hookDetailIntro},
	{hookImageRe, hookImage},
}

type upstreamStartKey struct{}

type sectionViewsPageKey struct{}

type sectionViewsPage struct {
	startIndex int
	hasLimit   bool
	limit      int
}

func deleteQueryKeyFold(query url.Values, target string) {
	for k := range query {
		if strings.EqualFold(k, target) {
			delete(query, k)
		}
	}
}

func newEmbyProxy(target *url.URL) *httputil.ReverseProxy {
	proxy := httputil.NewSingleHostReverseProxy(target)

	// 修改 Director 保证 Host 头正确
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.Host = target.Host
		if req.Method == http.MethodGet {
			if hookLatestRe.MatchString(req.URL.Path) || hookDetailsRe.MatchString(req.URL.Path) {
				if _, ok := libraryMap[queryValue(req.URL.Query(), "ParentId")]; ok {
					*req = *req.WithContext(context.WithValue(req.Context(), upstreamStartKey{}, time.Now()))
				}
			} else if m := hookSectionLatestRe.FindStringSubmatch(req.URL.Path); len(m) == 2 {
				if _, ok := libraryMap[m[1]]; ok {
					*req = *req.WithContext(context.WithValue(req.Context(), upstreamStartKey{}, time.Now()))
				}
			} else if hookSectionViewsRe.MatchString(req.URL.Path) && (len(config.Library) > 0 || len(config.Hide) > 0) {
				q := req.URL.Query()
				page := sectionViewsPage{}
				stripped := false
				if rawStart := queryValue(q, "StartIndex"); rawStart != "" {
					if n, err := strconv.Atoi(rawStart); err == nil && n > 0 {
						page.startIndex = n
					}
					deleteQueryKeyFold(q, "StartIndex")
					stripped = true
				}
				if rawLimit := queryValue(q, "Limit"); rawLimit != "" {
					if n, err := strconv.Atoi(rawLimit); err == nil && n >= 0 {
						page.hasLimit = true
						page.limit = n
					}
					deleteQueryKeyFold(q, "Limit")
					stripped = true
				}
				if stripped {
					req.URL.RawQuery = q.Encode()
					*req = *req.WithContext(context.WithValue(req.Context(), sectionViewsPageKey{}, page))
				}
			}
		}

		// 获取客户端IP
		clientIP, _, _ := net.SplitHostPort(req.RemoteAddr)
		if clientIP != "" {
			// X-Forwarded-For
			prior := req.Header.Get("X-Forwarded-For")
			if prior != "" {
				req.Header.Set("X-Forwarded-For", prior+", "+clientIP)
			} else {
				req.Header.Set("X-Forwarded-For", clientIP)
			}
			// X-Real-IP
			req.Header.Set("X-Real-IP", clientIP)
		}

		// X-Forwarded-Protocol
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		req.Header.Set("X-Forwarded-Protocol", scheme)
	}

	// 修改响应，处理重定向
	proxy.ModifyResponse = modifyResponse
	return proxy
}

func modifyResponse(resp *http.Response) error {
	// Emby 4.8/4.10 can return 500 when looking up a synthetic ID's primary image or HomeSection latestmedia items.
	syntheticLookupFailed := resp.StatusCode == http.StatusInternalServerError
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound && !syntheticLookupFailed {
		return nil
	}
	method := resp.Request.Method
	for _, hook := range responseHooks {
		if syntheticLookupFailed && hook.Pattern != hookImageRe && hook.Pattern != hookSectionLatestRe {
			continue
		}
		if method != http.MethodGet && !(method == http.MethodHead && hook.Pattern == hookImageRe) {
			continue
		}
		if hook.Pattern.MatchString(resp.Request.URL.Path) {
			hookStart := time.Now()
			err := hook.Handler(resp)
			log.WithFields(log.Fields{
				"route": hook.Pattern.String(), "duration_ms": time.Since(hookStart).Milliseconds(),
			}).Debug("proxy response hook")
			return err
		}
	}
	return nil
}

func decodeBodyByContentEncoding(body []byte, encoding string) ([]byte, error) {
	input := bytes.NewReader(body)
	switch encoding {
	case "gzip":
		reader, err := gzip.NewReader(input)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return io.ReadAll(reader)
	case "deflate":
		reader := flate.NewReader(input)
		defer reader.Close()
		return io.ReadAll(reader)
	case "br":
		return io.ReadAll(brotli.NewReader(input))
	default:
		return body, nil
	}
}

func replaceResponse(resp *http.Response, status int, body []byte, contentType string) error {
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch encoding {
	case "gzip", "deflate", "br":
		var err error
		body, err = encodeBodyByContentEncoding(body, encoding)
		if err != nil {
			return err
		}
		resp.Header.Set("Content-Encoding", encoding)
	default:
		resp.Header.Del("Content-Encoding")
	}
	if resp.Body != nil {
		// Drain small unread upstream bodies (e.g., 404/500 responses) so HTTP keep-alive connections can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}
	resp.Body = http.NoBody
	if resp.Request.Method != http.MethodHead {
		resp.Body = io.NopCloser(bytes.NewReader(body))
	}
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Set("Content-Type", contentType)
	for _, name := range []string{"ETag", "Last-Modified", "Content-Md5", "Digest", "Content-Digest", "Repr-Digest", "Content-Range", "Accept-Ranges", "Trailer"} {
		resp.Header.Del(name)
	}
	resp.StatusCode = status
	resp.Status = strconv.Itoa(status) + " " + http.StatusText(status)
	resp.TransferEncoding = nil
	resp.Trailer = nil
	return nil
}

func encodeBodyByContentEncoding(body []byte, encoding string) ([]byte, error) {
	var buf bytes.Buffer
	switch encoding {
	case "gzip":
		gz := gzip.NewWriter(&buf)
		_, err := gz.Write(body)
		if err != nil {
			return nil, err
		}
		gz.Close()
		return buf.Bytes(), nil
	case "deflate":
		df, err := flate.NewWriter(&buf, flate.DefaultCompression)
		if err != nil {
			return nil, err
		}
		_, err = df.Write(body)
		if err != nil {
			return nil, err
		}
		df.Close()
		return buf.Bytes(), nil
	case "br":
		br := brotli.NewWriter(&buf)
		_, err := br.Write(body)
		if err != nil {
			return nil, err
		}
		br.Close()
		return buf.Bytes(), nil
	default:
		return body, nil // 不压缩
	}
}
