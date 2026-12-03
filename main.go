package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/dgraph-io/badger/v4"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// ================== Config Struct ==================
type Config struct {
	EmbyServer string    `yaml:"emby_server"`
	LogLevel   string    `yaml:"log_level"`
	EmbyApiKey string    `yaml:"emby_api_key"`
	Hide       []string  `yaml:"hide"`
	Library    []Library `yaml:"library"`
}

type Library struct {
	Name         string `yaml:"name"`
	ResourceID   string `yaml:"resource_id"`
	ResourceType string `yaml:"resource_type"`
	Image        string `yaml:"image"`
}

func (l *Library) NeedRecursive() bool {
	return l.ResourceType != "collection"
}

// 返回参数名
func (l *Library) GetParamKey() string {
	switch l.ResourceType {
	case "collection":
		return "ParentId"
	case "tag":
		return "TagIds"
	case "genre":
		return "GenreIds"
	case "studio":
		return "StudioIds"
	case "person":
		return "PersonIds"
	default:
		return ""
	}
}

var config Config
var libraryMap = map[string]Library{}

var (
	hookViewsRe       = regexp.MustCompile(`/Users/[^/]+/Views$`)
	hookLatestRe      = regexp.MustCompile(`/Users/[^/]+/Items/Latest$`)
	hookDetailsRe     = regexp.MustCompile(`/Users/[^/]+/Items$`)
	hookDetailIntroRe = regexp.MustCompile(`/Users/[^/]+/Items/\d+$`)
	hookImageRe       = regexp.MustCompile(`/Items/(\d+)/Images/[Pp]rimary$`)
)

type ResponseHook struct {
	Pattern *regexp.Regexp
	Handler func(*http.Response) error
}

var responseHooks = []ResponseHook{
	{hookViewsRe, hookViews},
	{hookLatestRe, hookLatest},
	{hookDetailsRe, hookDetails},
	{hookDetailIntroRe, hookDetailIntro},
	{hookImageRe, hookImage},
}

var badgerDB *badger.DB

const (
	generatedCoverCacheControl = "public, max-age=86400"
	defaultCoverCacheControl   = "public, max-age=60"
)

// ================== Utility Functions ==================
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg Config
	decoder := yaml.NewDecoder(f)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func HashNameToID(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	return strconv.FormatUint(uint64(h.Sum32()), 10)
}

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
	baseURL string,
	query url.Values,
	headers http.Header,
	cookies []*http.Cookie,
) (map[string]interface{}, error) {
	client := &http.Client{}
	req, err := http.NewRequest("GET", baseURL, nil)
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
	resp, err := client.Do(req)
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

func getAllCollections(boxId string, orignalReq *http.Request) []map[string]interface{} {
	userId := getUserId(orignalReq)

	query := url.Values{}
	query.Set("ParentId", boxId)

	headers := http.Header{}
	setXEmbyParams(query, orignalReq.URL.Query(), headers, orignalReq.Header)

	headers.Set("Accept-Language", orignalReq.Header.Get("Accept-Language"))
	headers.Set("User-Agent", orignalReq.Header.Get("User-Agent"))
	headers.Set("accept", "application/json")

	cookies := orignalReq.Cookies()

	url := embyURL("/emby/Users/{userId}/Items", userId)
	data, err := doGetJSON(url, query, headers, cookies)
	if err != nil {
		return nil
	}
	var collections []map[string]interface{}
	for _, item := range data["Items"].([]interface{}) {
		collections = append(collections, item.(map[string]interface{}))
	}
	return collections
}

func getFirstBoxset(orignalReq *http.Request) map[string]interface{} {
	userId := getUserId(orignalReq)

	query := url.Values{}

	headers := http.Header{}
	setXEmbyParams(query, orignalReq.URL.Query(), headers, orignalReq.Header)

	headers.Set("Accept-Language", orignalReq.Header.Get("Accept-Language"))
	headers.Set("User-Agent", orignalReq.Header.Get("User-Agent"))
	headers.Set("accept", "application/json")

	cookies := orignalReq.Cookies()

	url := embyURL("/emby/Users/{userId}/Views", userId)
	data, err := doGetJSON(url, query, headers, cookies)
	if err != nil {
		return nil
	}
	var boxsets map[string]interface{}
	for _, item := range data["Items"].([]interface{}) {
		if item.(map[string]interface{})["CollectionType"] == "boxsets" {
			boxsets = item.(map[string]interface{})
			break
		}
	}
	if boxsets == nil {
		return nil
	}
	return boxsets
}

func ensureCollectionExist(id string, orignalReq *http.Request) bool {
	boxsets := getFirstBoxset(orignalReq)
	if boxsets == nil {
		log.Info("boxsets is nil")
		return false
	}
	collectionId := boxsets["Id"].(string)
	collections := getAllCollections(collectionId, orignalReq)
	if len(collections) == 0 {
		log.Info("collections is empty")
		return false
	}
	for _, collection := range collections {
		if collection["Id"].(string) == id {
			log.Info("collection exist", id)
			return true
		}
	}
	log.Info("collection not exist", id)
	return false
}

func getCoverItems(lib Library, apiKey string) ([]map[string]interface{}, error) {
	query := url.Values{}
	if lib.GetParamKey() != "" && lib.ResourceID != "" {
		query.Set(lib.GetParamKey(), lib.ResourceID)
	}
	query.Set("ImageTypeLimit", "1")
	if lib.NeedRecursive() {
		query.Set("Recursive", "true")
	}
	query.Set("Fields", "BasicSyncInfo,CanDelete,CanDownload,PrimaryImageAspectRatio,ProductionYear,Status,EndDate")
	query.Set("EnableTotalRecordCount", "true")
	query.Set("API_KEY", apiKey)

	headers := http.Header{"Accept": {"application/json"}}
	data, err := doGetJSON(embyURL("/emby/Items", ""), query, headers, nil)
	if err != nil {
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
	"StartIndex", "Limit", "Fields", "Filters", "Recursive", "SearchTerm", "SortBy", "SortOrder",
	"IncludeItemTypes", "ExcludeItemTypes", "MediaTypes", "Ids", "ExcludeItemIds", "AnyProviderIdEquals",
	"TagIds", "GenreIds", "StudioIds", "PersonIds", "Years", "IsFolder", "IsPlayed", "IsFavorite",
	"EnableImages", "ImageTypeLimit", "EnableImageTypes", "EnableUserData", "EnableTotalRecordCount",
	"GroupItemsIntoCollections",
}

func getItems(lib Library, originalReq *http.Request, defaults url.Values) (map[string]interface{}, error) {
	originalQuery := originalReq.URL.Query()
	query := url.Values{}
	for _, key := range virtualItemQueryParams {
		if value := queryValue(originalQuery, key); value != "" {
			query.Set(key, value)
		}
	}
	if query.Get("IncludeItemTypes") == "" {
		query.Set("IncludeItemTypes", "Movie,Series,Video,Game,MusicAlbum,Episode")
	}
	if lib.NeedRecursive() && !query.Has("Recursive") {
		query.Set("Recursive", "true")
	}
	for key, values := range defaults {
		if !query.Has(key) {
			query[key] = values
		}
	}
	if key := lib.GetParamKey(); key != "" && lib.ResourceID != "" {
		query.Set(key, lib.ResourceID)
	} else {
		return nil, errors.New("virtual library has no upstream resource")
	}

	headers := http.Header{"Accept": {"application/json"}}
	setXEmbyParams(query, originalQuery, headers, originalReq.Header)
	for _, key := range []string{"Accept-Language", "User-Agent"} {
		if value := originalReq.Header.Get(key); value != "" {
			headers.Set(key, value)
		}
	}
	endpoint := embyURL("/emby/Users/{userId}/Items", getUserId(originalReq))
	data, err := doGetJSON(endpoint, query, headers, originalReq.Cookies())
	if err != nil {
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

func hookImage(resp *http.Response) error {
	match := hookImageRe.FindStringSubmatch(resp.Request.URL.Path)
	if match == nil {
		return nil
	}
	lib, ok := libraryMap[match[1]]
	if !ok {
		return nil
	}
	var image []byte
	if lib.Image != "" {
		userImage, err := os.ReadFile(lib.Image)
		if err != nil {
			return err
		}
		image = userImage
		// 设置缓存响应头
		resp.Header.Set("Cache-Control", generatedCoverCacheControl)
	} else {
		// image = []byte{}
		path := fmt.Sprintf("images/%s.png", lib.Name)
		// check if file exists
		if _, err := os.Stat(path); os.IsNotExist(err) {
			placeholder, err := os.ReadFile("assets/placeholder.png")
			if err != nil {
				return err
			}
			image = placeholder
			resp.Header.Set("Cache-Control", defaultCoverCacheControl)
		} else {
			image, err = os.ReadFile(path)
			if err != nil {
				return err
			}
			resp.Header.Set("Cache-Control", generatedCoverCacheControl)
		}
	}
	return replaceResponse(resp, http.StatusOK, image, http.DetectContentType(image))
}

func hookDetailIntro(resp *http.Response) error {
	template := `{
    "Name": "Sample Library",
    "ServerId": "",
    "Id": "1241",
    "Guid": "470c3d1e3b5e4a0287ad485a5cf67207",
    "Etag": "8281abb37d32a2b95db7e5a5df4407a4",
    "DateCreated": "2025-04-19T09:07:17.0000000Z",
    "CanDelete": false,
    "CanDownload": false,
    "PresentationUniqueKey": "470c3d1e3b5e4a0287ad485a5cf67207",
    "SupportsSync": true,
    "SortName": "Sample Library",
    "ForcedSortName": "Sample Library",
    "ExternalUrls": [],
    "Taglines": [],
    "RemoteTrailers": [],
    "ProviderIds": {},
    "IsFolder": true,
    "ParentId": "1",
    "Type": "CollectionFolder",
    "UserData": {
        "PlaybackPositionTicks": 0,
        "IsFavorite": false,
        "Played": false
    },
    "ChildCount": 1,
    "DisplayPreferencesId": "470c3d1e3b5e4a0287ad485a5cf67207",
    "PrimaryImageAspectRatio": 1.7777777777777777,
    "CollectionType": "tvshows",
    "ImageTags": {
        "Primary": "79219cbf328f6dfc6e2b3ad599233d34"
    },
    "BackdropImageTags": [],
    "LockedFields": [],
    "LockData": false,
    "Subviews": [
        "series",
        "studios",
        "genres",
        "episodes",
        "series",
        "folders"
    ]
}`
	// get id after Items/
	components := strings.Split(resp.Request.URL.Path, "/")
	id := components[len(components)-1]
	lib, ok := libraryMap[id]
	if !ok {
		return nil
	}
	log.Debug("hookDetailIntro id", id)
	var data map[string]interface{}
	err := json.Unmarshal([]byte(template), &data)
	if err != nil {
		return err
	}
	// 用库名和 hash id 替换
	data["Name"] = lib.Name
	data["Id"] = id
	data["ImageTags"] = map[string]string{
		"Primary": id,
	}
	bodyBytes, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, bodyBytes, "application/json")
}

func hookDetails(resp *http.Response) error {
	log.Debug("hookDetails")
	query, err := url.ParseQuery(resp.Request.URL.RawQuery)
	if err != nil {
		return nil
	}
	parentId := queryValue(query, "ParentId")
	lib, ok := libraryMap[parentId]
	if !ok {
		// NetEase Popcorn can request the library home through Items.
		if isLibraryHomeQuery(query) {
			return hookViews(resp)
		}
		return nil
	}
	data, err := getItems(lib, resp.Request, nil)
	if err != nil {
		return handleVirtualItemsError(resp, err)
	}
	return writeVirtualItems(resp, data)
}

func isLibraryHomeQuery(query url.Values) bool {
	for key, values := range query {
		switch strings.ToLower(key) {
		case "api_key", "x-emby-token", "x-emby-authorization", "x-emby-client",
			"x-emby-device-name", "x-emby-device-id", "x-emby-client-version", "x-emby-language",
			"fields", "enableimages", "enableimagetypes", "imagetypelimit", "enableuserdata",
			"sortby", "sortorder":
		case "recursive":
			if len(values) != 1 || !strings.EqualFold(values[0], "false") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func hookLatest(resp *http.Response) error {
	query, err := url.ParseQuery(resp.Request.URL.RawQuery)
	if err != nil {
		return nil
	}
	lib, ok := libraryMap[queryValue(query, "ParentId")]
	if !ok {
		return nil
	}
	data, err := getItems(lib, resp.Request, url.Values{
		"SortBy":    {"DateLastContentAdded,DateCreated,SortName"},
		"SortOrder": {"Descending"},
		"IsPlayed":  {"false"},
	})
	if err != nil {
		return handleVirtualItemsError(resp, err)
	}
	return writeVirtualItems(resp, data["Items"])
}

func writeVirtualItems(resp *http.Response, result interface{}) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, body, "application/json")
}

func handleVirtualItemsError(resp *http.Response, err error) error {
	var status *upstreamStatusError
	if !errors.As(err, &status) || status.status != http.StatusUnauthorized && status.status != http.StatusForbidden {
		return err
	}
	resp.Header.Del("WWW-Authenticate")
	for _, challenge := range status.challenges {
		resp.Header.Add("WWW-Authenticate", challenge)
	}
	return replaceResponse(resp, status.status, []byte(http.StatusText(status.status)), "text/plain; charset=utf-8")
}

func hookViews(resp *http.Response) error {
	template := `{
		"BackdropImageTags": [],
		"CanDelete": false,
		"CanDownload": false,
		"ChildCount": 1,
		"CollectionType": "tvshows",
		"DateCreated": "2025-04-19T09:07:17.0000000Z",
		"DisplayPreferencesId": "470c3d1e3b5e4a0287ad485a5cf67207",
		"Etag": "8281abb37d32a2b95db7e5a5df4407a4",
		"ExternalUrls": [],
		"ForcedSortName": "Sample Library",
		"Guid": "470c3d1e3b5e4a0287ad485a5cf67207",
		"Id": "1241",
		"ImageTags": {
			"Primary": "79219cbf328f6dfc6e2b3ad599233d34"
		},
		"IsFolder": true,
		"LockData": false,
		"LockedFields": [],
		"Name": "Sample Library",
		"ParentId": "1",
		"PresentationUniqueKey": "470c3d1e3b5e4a0287ad485a5cf67207",
		"PrimaryImageAspectRatio": 1.7777777777777777,
		"ProviderIds": {},
		"RemoteTrailers": [],
		"ServerId": "",
		"SortName": "Sample Library",
		"Taglines": [],
		"Type": "CollectionFolder",
		"UserData": {
			"IsFavorite": false,
			"PlaybackPositionTicks": 0,
			"Played": false
		}
	}`
	if resp.StatusCode != http.StatusOK || len(config.Library) == 0 && len(config.Hide) == 0 {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch encoding {
	case "", "identity", "br", "deflate", "gzip":
	default:
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	// Keep the original bytes and headers available if this is not a library view.
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	body, err := decodeBodyByContentEncoding(raw, encoding)
	if err != nil {
		return nil
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(body, &data) != nil {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(data["Items"], &items) != nil || len(items) == 0 {
		return nil
	}

	var serverID string
	visible := make([]json.RawMessage, 0, len(items))
	hideAll := slices.Contains(config.Hide, "all")
	directViews := hookViewsRe.MatchString(resp.Request.URL.Path)
	for _, item := range items {
		var view struct {
			Type           string
			ServerID       string
			CollectionType string
		}
		if json.Unmarshal(item, &view) != nil {
			return nil
		}
		switch view.Type {
		case "CollectionFolder", "UserView":
		case "Channel", "LiveTvChannel":
			if !directViews {
				return nil
			}
		default:
			return nil
		}
		if serverID == "" {
			serverID = view.ServerID
		}
		if !hideAll && !slices.Contains(config.Hide, view.CollectionType) {
			visible = append(visible, item)
		}
	}
	if len(config.Library) > 0 && serverID == "" {
		return nil
	}
	if len(visible) == len(items) && len(config.Library) == 0 {
		return nil
	}
	result := make([]json.RawMessage, 0, len(config.Library)+len(visible))
	for _, lib := range config.Library {
		var item map[string]interface{}
		if err := json.Unmarshal([]byte(template), &item); err != nil {
			return err
		}
		id := HashNameToID(lib.Name)
		item["Name"] = lib.Name
		item["SortName"] = lib.Name
		item["ForcedSortName"] = lib.Name
		item["Id"] = id
		item["ImageTags"] = map[string]string{"Primary": id}
		item["ServerId"] = serverID
		encoded, err := json.Marshal(item)
		if err != nil {
			return err
		}
		result = append(result, encoded)
	}
	result = append(result, visible...)
	data["Items"], err = json.Marshal(result)
	if err != nil {
		return err
	}
	if _, ok := data["TotalRecordCount"]; ok {
		data["TotalRecordCount"] = json.RawMessage(strconv.Itoa(len(result)))
	}
	newBody, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, newBody, "application/json")
}

func modifyResponse(resp *http.Response) error {
	// A missing virtual ID can yield 404. Other upstream statuses retain their meaning.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return nil
	}
	method := resp.Request.Method
	for _, hook := range responseHooks {
		if method != http.MethodGet && !(method == http.MethodHead && hook.Pattern == hookImageRe) {
			continue
		}
		if hook.Pattern.MatchString(resp.Request.URL.Path) {
			log.Debug("matched", resp.Request.URL.Path)
			log.Debug("hook", hook.Pattern.String())
			log.Debug("hook start", resp.Request.URL.Path)
			hookStart := time.Now()
			err := hook.Handler(resp)
			log.Debugf("hook %s cost: %v", resp.Request.URL.Path, time.Since(hookStart))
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

func getImage(lib *Library) error {
	alreadyGenerated := false
	err := badgerDB.View(func(txn *badger.Txn) error {
		item, err := txn.Get([]byte(lib.Name))
		if err != nil {
			// 只在不是not found时打印
			if err != badger.ErrKeyNotFound {
				log.Warn("badgerDB.View error", err)
			}
			return nil
		}
		return item.Value(func(val []byte) error {
			if string(val) == "1" {
				log.Debug("badgerDB.View item", lib.Name, "already generated")
				alreadyGenerated = true
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	fileName := fmt.Sprintf("images/%s.png", lib.Name)
	fileExist, err := os.Stat(fileName)
	if alreadyGenerated && err == nil && fileExist.Size() > 0 {
		return nil
	}
	log.Debug("cover gen start", lib.Name)

	items, err := getCoverItems(*lib, config.EmbyApiKey)
	if err != nil {
		return err
	}
	itemCount := len(items)
	if itemCount == 0 {
		log.Debug("no available image", lib.Name)
		return nil // 没有可用图片
	}

	var selected []map[string]interface{}
	if itemCount <= 9 {
		selected = items
	} else {
		// 洗牌
		rand.Shuffle(itemCount, func(i, j int) { items[i], items[j] = items[j], items[i] })
		selected = items[:9]
	}

	downloaded := false
	for i, item := range selected {
		imageTags, ok := item["ImageTags"].(map[string]interface{})
		if !ok {
			continue
		}
		imageId, ok := imageTags["Primary"].(string)
		if !ok {
			continue
		}
		itemId, ok := item["Id"].(string)
		if !ok {
			continue
		}
		imageUrl := fmt.Sprintf("%s/emby/Items/%s/Images/Primary?maxHeight=600&maxWidth=400&tag=%s&quality=90", config.EmbyServer, itemId, imageId)
		image, err := http.Get(imageUrl)
		if err != nil {
			return err
		}
		if image.StatusCode != http.StatusOK {
			image.Body.Close()
			return fmt.Errorf("download cover image: upstream returned HTTP %d", image.StatusCode)
		}
		imageBytes, err := io.ReadAll(image.Body)
		image.Body.Close()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(fmt.Sprintf("images/%s", lib.Name), 0755); err != nil {
			return err
		}
		err = os.WriteFile(fmt.Sprintf("images/%s/%d.jpg", lib.Name, i+1), imageBytes, 0644)
		if err != nil {
			return err
		}
		downloaded = true
	}
	if !downloaded {
		return nil
	}
	// uv run python gen.py
	// call cmd to gen image
	cmd := exec.Command("uv", "run", "python", "cover_gen.py", lib.Name)
	cmd.Dir = "."
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err != nil {
		return err
	}

	return badgerDB.Update(func(txn *badger.Txn) error {
		return txn.Set([]byte(lib.Name), []byte("1"))
	})
}

func main() {
	cfg, err := LoadConfig("config.yaml")
	if err != nil {
		log.Warn("LoadConfig error", err)
		return
	}
	config = *cfg

	// 设置日志级别
	switch strings.ToLower(config.LogLevel) {
	case "debug":
		log.SetLevel(log.DebugLevel)
	case "warn":
		log.SetLevel(log.WarnLevel)
	case "error":
		log.SetLevel(log.ErrorLevel)
	default:
		log.SetLevel(log.InfoLevel)
	}
	log.SetFormatter(&log.TextFormatter{
		FullTimestamp: true,
	})

	// 初始化 Badger
	badgerDB, err = badger.Open(badger.DefaultOptions("images/badger_db").WithLogger(nil))
	if err != nil {
		log.Warn("badger open error", err)
		return
	}
	defer badgerDB.Close()

	for _, lib := range config.Library {
		libraryMap[HashNameToID(lib.Name)] = lib
	}

	target, err := url.Parse(config.EmbyServer)
	if err != nil {
		log.Warn("url.Parse error", err)
		return
	}

	proxy := httputil.NewSingleHostReverseProxy(target)

	// 修改 Director 保证 Host 头正确
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.Host = target.Host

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
	proxy.ModifyResponse = func(resp *http.Response) error {
		return modifyResponse(resp)
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		proxy.ServeHTTP(w, r)
	})

	// 异步获取图片
	for _, lib := range config.Library {
		libCopy := lib // 防止闭包变量问题
		go func(l Library) {
			// 这里可以只传递 l 和必要的参数
			// 比如 userId、token 等
			// getImage 需要调整为接收这些参数
			err := getImage(&l)
			if err != nil {
				log.Warn("getImage error", err)
			}
		}(libCopy)
	}

	log.Info("emby-virtual-lib listen on :8000")
	http.ListenAndServe(":8000", nil)
}
