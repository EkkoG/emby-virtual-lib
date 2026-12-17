package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	virtualLookupTimeout = 5 * time.Second
	coverRequestTimeout  = 15 * time.Second
	coverCandidateLimit  = 100
	defaultVirtualTypes  = "Movie,Series,Video,Game,MusicAlbum,Episode"
)

var errSourceFilterConflict = errors.New("request filter conflicts with the virtual library's source filter")

// 获取 userId
func getUserId(req *http.Request) string {
	path := req.URL.Path
	start := strings.LastIndex(path, "/Users/")
	if start < 0 {
		return ""
	}
	userID, _, _ := strings.Cut(path[start+len("/Users/"):], "/")
	return userID
}

// 拼接 Emby API URL
func embyURL(path string, userId string) string {
	return strings.TrimRight(config.EmbyServer, "/") + strings.Replace(path, "{userId}", url.PathEscape(userId), 1)
}

type upstreamStatusError struct {
	status     int
	challenges []string
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("upstream returned HTTP %d", e.status)
}

// 通用 GET 请求并解析 JSON
func doGetJSON(
	ctx context.Context,
	baseURL string,
	query url.Values,
	headers http.Header,
	cookies []*http.Cookie,
) (map[string]interface{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL, nil)
	if err != nil {
		return nil, err
	}
	if query != nil {
		req.URL.RawQuery = query.Encode()
	}
	for k, v := range headers {
		for _, vv := range v {
			req.Header.Add(k, vv)
		}
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &upstreamStatusError{
			status: resp.StatusCode, challenges: resp.Header.Values("WWW-Authenticate"),
		}
	}
	var data map[string]interface{}
	decoder := json.NewDecoder(resp.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return nil, err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("invalid trailing bytes in upstream JSON")
	}
	return data, nil
}

// 优化 X-Emby 参数处理，优先 originalQuery，其次 header，最后 query
func setXEmbyParams(query, originalQuery url.Values, headers http.Header, originalHeaders http.Header) {
	for key, values := range originalQuery {
		if strings.EqualFold(key, "api_key") {
			query[key] = append([]string(nil), values...)
		}
	}
	xEmbyKeys := []string{"X-Emby-Client", "X-Emby-Device-Name", "X-Emby-Device-Id", "X-Emby-Client-Version", "X-Emby-Token", "X-Emby-Language", "X-Emby-Authorization"}
	for _, key := range xEmbyKeys {
		val := queryValue(originalQuery, key)
		if val != "" {
			query.Set(key, val)
		}
		headerVal := originalHeaders.Get(key)
		if headerVal != "" {
			headers.Set(key, headerVal)
		}
	}
	if authorization := originalHeaders.Get("Authorization"); authorization != "" {
		headers.Set("Authorization", authorization)
	}
}

func queryValue(query url.Values, key string) string {
	if value, ok := query[key]; ok && len(value) > 0 {
		return value[0]
	}
	for name, values := range query {
		if strings.EqualFold(name, key) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func (s LibrarySource) apply(query url.Values) {
	query.Set("ParentId", s.ID)
	query.Set("Recursive", strconv.FormatBool(s.Type == sourceLibrary))
	// Emby can group results into collections whose members are outside the source.
	query.Set("GroupItemsIntoCollections", "false")
	if s.Filter != nil {
		query.Set(s.Filter.queryKey(), s.Filter.queryValue())
	}
}

func getCoverItems(ctx context.Context, lib Library, apiKey string) ([]map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(ctx, coverRequestTimeout)
	defer cancel()
	query := url.Values{}
	lib.Source.apply(query)
	if lib.Source.Filter != nil && lib.Source.Filter.Type == filterFavorite {
		// Global /emby/Items cover lookup has no user context, so drop user-scoped IsFavorite.
		query.Del("IsFavorite")
	}
	query.Set("ImageTypeLimit", "1")
	query.Set("EnableImages", "true")
	query.Set("EnableImageTypes", "Primary")
	query.Set("EnableUserData", "false")
	query.Set("Limit", strconv.Itoa(coverCandidateLimit))
	query.Set("EnableTotalRecordCount", "false")
	query.Set("API_KEY", apiKey)

	headers := http.Header{"Accept": {"application/json"}}
	data, err := doGetJSON(ctx, embyURL("/emby/Items", ""), query, headers, nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("fetch cover items: %w", ctx.Err())
		}
		var status *upstreamStatusError
		if errors.As(err, &status) {
			return nil, fmt.Errorf("fetch cover items: %w", status)
		}
		// Transport errors may contain the request URL and its API key.
		return nil, errors.New("failed to fetch cover items")
	}
	rawItems, ok := data["Items"].([]interface{})
	if !ok {
		return nil, errors.New("invalid cover item list")
	}
	items := make([]map[string]interface{}, 0, len(rawItems))
	for _, rawItem := range rawItems {
		item, ok := rawItem.(map[string]interface{})
		if !ok {
			return nil, errors.New("invalid item in cover list")
		}
		items = append(items, item)
	}
	return items, nil
}

// The virtual collection supplies the scope. The client still controls the list query.
var virtualItemQueryParams = []string{
	"StartIndex", "Limit", "Fields", "Filters", "SearchTerm", "SortBy", "SortOrder",
	"IncludeItemTypes", "ExcludeItemTypes", "MediaTypes", "Ids", "ExcludeItemIds", "AnyProviderIdEquals",
	"TagIds", "GenreIds", "StudioIds", "PersonIds", "Years", "IsFolder", "IsPlayed", "IsFavorite",
	"EnableImages", "ImageTypeLimit", "EnableImageTypes", "EnableUserData", "EnableTotalRecordCount",
}

func getItems(lib Library, originalReq *http.Request, defaults url.Values) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(originalReq.Context(), virtualLookupTimeout)
	defer cancel()
	originalQuery := originalReq.URL.Query()
	if filter := lib.Source.Filter; filter != nil {
		wantVal := filter.queryValue()
		for key, values := range originalQuery {
			if strings.EqualFold(key, filter.queryKey()) {
				match := len(values) == 1 && (values[0] == wantVal || (filter.Type == filterFavorite && strings.EqualFold(values[0], wantVal)))
				if !match {
					return nil, errSourceFilterConflict
				}
			}
		}
	}
	query := url.Values{}
	for _, key := range virtualItemQueryParams {
		if value := queryValue(originalQuery, key); value != "" {
			query.Set(key, value)
		}
	}
	if query.Get("IncludeItemTypes") == "" {
		itemTypes := defaultVirtualTypes
		switch lib.CollectionType {
		case collectionMovies:
			itemTypes = "Movie"
		case collectionTVShows:
			itemTypes = "Series"
		}
		query.Set("IncludeItemTypes", itemTypes)
	}
	for key, values := range defaults {
		if !query.Has(key) {
			query[key] = values
		}
	}
	lib.Source.apply(query)

	headers := http.Header{"Accept": {"application/json"}}
	setXEmbyParams(query, originalQuery, headers, originalReq.Header)
	for _, key := range []string{"Accept-Language", "User-Agent"} {
		if value := originalReq.Header.Get(key); value != "" {
			headers.Set(key, value)
		}
	}
	endpoint := embyURL("/emby/Users/{userId}/Items", getUserId(originalReq))
	data, err := doGetJSON(ctx, endpoint, query, headers, originalReq.Cookies())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var status *upstreamStatusError
		if errors.As(err, &status) {
			return nil, status
		}
		// A transport error can include the upstream URL and its API key.
		return nil, errors.New("failed to fetch virtual library items")
	}
	items, ok := data["Items"].([]interface{})
	if !ok {
		return nil, errors.New("invalid virtual library item list")
	}
	for _, item := range items {
		if _, ok := item.(map[string]interface{}); !ok {
			return nil, errors.New("invalid item in virtual library list")
		}
	}
	return data, nil
}
