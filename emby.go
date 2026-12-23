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
	"sync"
	"time"
)

const (
	virtualLookupTimeout = 5 * time.Second
	coverRequestTimeout  = 15 * time.Second
	coverCandidateLimit  = 100
	dailyPicksCacheTTL   = 60 * time.Second
	defaultVirtualTypes  = "Movie,Series,Video,Game,MusicAlbum,Episode"
)

type dailyPicksCacheEntry struct {
	ids       []string
	expiresAt time.Time
}

var (
	dailyPicksCacheMu sync.Mutex
	dailyPicksCache   = map[string]dailyPicksCacheEntry{}
)

func fetchDailyPicksIDs(ctx context.Context, ruleID, userID, apiKey string) ([]string, error) {
	cacheKey := ruleID + "|" + strings.ToLower(strings.TrimSpace(userID))
	now := time.Now()
	dailyPicksCacheMu.Lock()
	if entry, ok := dailyPicksCache[cacheKey]; ok && now.Before(entry.expiresAt) {
		ids := append([]string(nil), entry.ids...)
		dailyPicksCacheMu.Unlock()
		return ids, nil
	}
	dailyPicksCacheMu.Unlock()

	query := url.Values{}
	query.Set("RuleId", ruleID)
	if strings.TrimSpace(userID) != "" {
		query.Set("UserId", userID)
	}
	if apiKey != "" {
		query.Set("API_KEY", apiKey)
	}
	headers := http.Header{"Accept": {"application/json"}}
	data, err := doGetJSON(ctx, embyURL("/emby/DailyPicks/UserPicks", ""), query, headers, nil)
	if err != nil {
		return nil, err
	}
	rawIDs, _ := data["ItemIds"].([]interface{})
	ids := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		switch v := raw.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				ids = append(ids, s)
			}
		case json.Number:
			if s := strings.TrimSpace(v.String()); s != "" {
				ids = append(ids, s)
			}
		}
	}
	if len(ids) > 0 {
		dailyPicksCacheMu.Lock()
		dailyPicksCache[cacheKey] = dailyPicksCacheEntry{
			ids:       append([]string(nil), ids...),
			expiresAt: time.Now().Add(dailyPicksCacheTTL),
		}
		dailyPicksCacheMu.Unlock()
	}
	return ids, nil
}

func reorderItemsByIDs(items []interface{}, orderIDs []string) []interface{} {
	if len(items) <= 1 || len(orderIDs) == 0 {
		return items
	}
	rank := make(map[string]int, len(orderIDs))
	for i, id := range orderIDs {
		if _, exists := rank[id]; !exists {
			rank[id] = i
		}
	}
	ordered := make([]interface{}, len(items))
	copy(ordered, items)
	// Insertion sort preserves relative order for any unranked items and is fast for <= 200 items.
	for i := 1; i < len(ordered); i++ {
		cur := ordered[i]
		curRank := itemRank(cur, rank)
		j := i - 1
		for j >= 0 && itemRank(ordered[j], rank) > curRank {
			ordered[j+1] = ordered[j]
			j--
		}
		ordered[j+1] = cur
	}
	return ordered
}

func itemRank(raw interface{}, rank map[string]int) int {
	m, ok := raw.(map[string]interface{})
	if !ok {
		return len(rank) + 1
	}
	id, _ := m["Id"].(string)
	if r, ok := rank[id]; ok {
		return r
	}
	return len(rank) + 1
}

var errSourceFilterConflict = errors.New("request filter conflicts with the virtual library's source filter")

// 获取 userId
func getUserId(req *http.Request) string {
	parts := strings.Split(req.URL.Path, "/")
	for i := len(parts) - 2; i >= 0; i-- {
		if strings.EqualFold(parts[i], "Users") {
			return parts[i+1]
		}
	}
	return ""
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
		query.Set(s.Filter.queryKey(), s.Filter.ID)
	}
}

func getCoverItems(ctx context.Context, lib Library, apiKey string) ([]map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(ctx, coverRequestTimeout)
	defer cancel()
	query := url.Values{}
	if lib.Source.Type == sourceDailyPicks {
		ids, err := fetchDailyPicksIDs(ctx, lib.Source.ID, "", apiKey)
		if err != nil {
			return nil, fmt.Errorf("fetch daily picks cover ids: %w", err)
		}
		if len(ids) == 0 {
			return []map[string]interface{}{}, nil
		}
		query.Set("Ids", strings.Join(ids, ","))
		query.Set("Recursive", "true")
		query.Set("GroupItemsIntoCollections", "false")
	} else {
		lib.Source.apply(query)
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
	"StartIndex", "Limit", "Fields", "Filters", "SearchTerm", "SortBy", "SortOrder", "RandomSeed",
	"IncludeItemTypes", "ExcludeItemTypes", "MediaTypes", "Ids", "ExcludeItemIds", "AnyProviderIdEquals",
	"TagIds", "GenreIds", "StudioIds", "PersonIds", "Years", "IsFolder", "IsPlayed", "IsFavorite",
	"EnableImages", "ImageTypeLimit", "EnableImageTypes", "EnableUserData", "EnableTotalRecordCount",
}

func appendCSVTokenIfMissing(csv, token string) string {
	for _, part := range strings.Split(csv, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return csv
		}
	}
	if strings.TrimSpace(csv) == "" {
		return token
	}
	return csv + "," + token
}

func getItems(lib Library, originalReq *http.Request, defaults url.Values, ensurePortraitFields bool) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(originalReq.Context(), virtualLookupTimeout)
	defer cancel()
	originalQuery := originalReq.URL.Query()
	if filter := lib.Source.Filter; filter != nil {
		for key, values := range originalQuery {
			if strings.EqualFold(key, filter.queryKey()) && (len(values) != 1 || values[0] != filter.ID) {
				return nil, errSourceFilterConflict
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
	if ensurePortraitFields {
		if imgTypes := query.Get("EnableImageTypes"); strings.TrimSpace(imgTypes) != "" {
			query.Set("EnableImageTypes", appendCSVTokenIfMissing(imgTypes, "Primary"))
		}
		query.Set("Fields", appendCSVTokenIfMissing(query.Get("Fields"), "PrimaryImageAspectRatio"))
	}

	var dailyOrderIDs []string
	dailyManualPage := false
	dailyStartIndex := 0
	dailyHasLimit := false
	dailyLimit := 0
	dailyEmptyResult := false
	if lib.Source.Type == sourceDailyPicks {
		ids, err := fetchDailyPicksIDs(ctx, lib.Source.ID, getUserId(originalReq), config.EmbyApiKey)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var status *upstreamStatusError
			if errors.As(err, &status) {
				return nil, status
			}
			return nil, errors.New("failed to fetch daily picks ids")
		}
		if len(ids) == 0 {
			dailyEmptyResult = true
		} else if reqIDs := query.Get("Ids"); reqIDs != "" {
			allowed := make(map[string]struct{}, len(ids))
			for _, id := range ids {
				allowed[id] = struct{}{}
			}
			filtered := make([]string, 0)
			for _, raw := range strings.Split(reqIDs, ",") {
				id := strings.TrimSpace(raw)
				if _, ok := allowed[id]; ok {
					filtered = append(filtered, id)
				}
			}
			if len(filtered) == 0 {
				dailyEmptyResult = true
			} else {
				ids = filtered
			}
		}
		if dailyEmptyResult {
			// Verify client credentials against upstream before returning an empty 200 OK.
			query = url.Values{
				"Limit":                  {"0"},
				"EnableTotalRecordCount": {"false"},
			}
		} else {
			dailyOrderIDs = ids
			query.Set("Ids", strings.Join(ids, ","))
			query.Set("Recursive", "true")
			query.Set("GroupItemsIntoCollections", "false")
			if query.Get("SortBy") == "" {
				// Fetch the full bounded candidate set so pagination preserves DailyPicks ranking.
				if rawStart := query.Get("StartIndex"); rawStart != "" {
					if n, err := strconv.Atoi(rawStart); err == nil && n > 0 {
						dailyStartIndex = n
					}
					query.Del("StartIndex")
					dailyManualPage = true
				}
				if rawLimit := query.Get("Limit"); rawLimit != "" {
					if n, err := strconv.Atoi(rawLimit); err == nil && n >= 0 {
						dailyHasLimit = true
						dailyLimit = n
					}
					query.Del("Limit")
					dailyManualPage = true
				}
			}
		}
	} else {
		lib.Source.apply(query)
	}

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
	if dailyEmptyResult {
		return map[string]interface{}{
			"Items":            []interface{}{},
			"TotalRecordCount": 0,
		}, nil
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
	if len(dailyOrderIDs) > 0 && query.Get("SortBy") == "" {
		ordered := reorderItemsByIDs(items, dailyOrderIDs)
		total := len(ordered)
		if dailyManualPage {
			start := dailyStartIndex
			if start > total {
				start = total
			}
			end := total
			if dailyHasLimit && dailyLimit < end-start {
				end = start + dailyLimit
			}
			ordered = ordered[start:end]
		}
		data["Items"] = ordered
		if _, hasTotal := data["TotalRecordCount"]; hasTotal {
			data["TotalRecordCount"] = total
		}
	}
	return data, nil
}
