package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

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
    "ImageTags": {
        "Primary": "79219cbf328f6dfc6e2b3ad599233d34"
    },
    "BackdropImageTags": [],
    "LockedFields": [],
    "LockData": false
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
	setVirtualCollectionType(data, lib.CollectionType)
	switch lib.CollectionType {
	case collectionMovies:
		data["Subviews"] = []string{"movies", "folders"}
	case collectionTVShows:
		data["Subviews"] = []string{"series", "studios", "genres", "episodes", "series", "folders"}
	default:
		data["Subviews"] = []string{"folders"}
	}
	data["ImageTags"] = map[string]string{
		"Primary": id,
	}
	bodyBytes, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, bodyBytes, "application/json")
}

func setVirtualCollectionType(item map[string]interface{}, collectionType string) {
	// Emby does not set CollectionType for mixed libraries.
	if collectionType != collectionMixed {
		item["CollectionType"] = collectionType
	}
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
	return respondVirtualItems(resp, lib, "items", false, false)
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
	return respondVirtualItems(resp, lib, "latest", true, true)
}

func hookSectionLatest(resp *http.Response) error {
	m := hookSectionLatestRe.FindStringSubmatch(resp.Request.URL.Path)
	if len(m) != 2 {
		return nil
	}
	lib, ok := libraryMap[m[1]]
	if !ok {
		return nil
	}
	return respondVirtualItems(resp, lib, "section_latest", true, false)
}

func respondVirtualItems(resp *http.Response, lib Library, routeLabel string, latestDefaults bool, unwrapItems bool) error {
	start := time.Now()
	fields := log.Fields{"route": routeLabel, "initial_status": resp.StatusCode}
	firstStart, _ := resp.Request.Context().Value(upstreamStartKey{}).(time.Time)
	if !firstStart.IsZero() {
		fields["initial_headers_ms"] = start.Sub(firstStart).Milliseconds()
	} else {
		firstStart = start
	}
	var defaults url.Values
	if latestDefaults {
		defaults = url.Values{}
		if lib.Source.Type != sourceDailyPicks {
			defaults.Set("SortBy", "DateLastContentAdded,DateCreated,SortName")
			defaults.Set("SortOrder", "Descending")
			defaults.Set("IsPlayed", "false")
		}
		if routeLabel == "section_latest" && lib.HomeSection != nil {
			hs := lib.HomeSection
			if hs.SortBy != "" {
				defaults.Set("SortBy", hs.SortBy)
				if strings.EqualFold(hs.SortBy, "Random") && hs.SortOrder == "" {
					defaults.Del("SortOrder")
				}
			}
			if hs.SortOrder != "" {
				defaults.Set("SortOrder", hs.SortOrder)
			}
			if hs.IsPlayed != nil {
				defaults.Set("IsPlayed", strconv.FormatBool(*hs.IsPlayed))
			}
		}
	}
	data, lookupErr := getItems(lib, resp.Request, defaults)
	rewriteStart := time.Now()
	fields["lookup_ms"] = rewriteStart.Sub(start).Milliseconds()
	var err error
	result := "ok"
	switch {
	case lookupErr != nil:
		err = handleVirtualItemsError(resp, lookupErr)
		var status *upstreamStatusError
		switch {
		case errors.Is(lookupErr, errSourceFilterConflict):
			result = "filter_conflict"
		case errors.Is(lookupErr, context.DeadlineExceeded):
			result = "timeout"
		case errors.Is(lookupErr, context.Canceled):
			result = "canceled"
		case errors.As(lookupErr, &status):
			result = "upstream_status"
			fields["lookup_status"] = status.status
		default:
			result = "lookup_error"
		}
	case unwrapItems:
		err = writeVirtualItems(resp, data["Items"])
	default:
		err = writeVirtualItems(resp, data)
	}
	elapsed := time.Since(firstStart)
	fields["rewrite_ms"] = time.Since(rewriteStart).Milliseconds()
	fields["total_headers_ms"] = elapsed.Milliseconds()
	fields["result"] = result
	switch {
	case err == nil:
		fields["status"] = resp.StatusCode
		fields["response_bytes"] = resp.ContentLength
	case result != "canceled":
		fields["status"] = http.StatusBadGateway
		if lookupErr == nil {
			fields["result"] = "rewrite_error"
		}
	}
	entry := log.WithFields(fields)
	if result == "timeout" {
		entry.Warn("virtual library response")
	} else if result != "canceled" && elapsed >= 500*time.Millisecond {
		entry.Info("slow virtual library response")
	} else {
		entry.Debug("virtual library response")
	}
	return err
}

func writeVirtualItems(resp *http.Response, result interface{}) error {
	body, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, body, "application/json")
}

func handleVirtualItemsError(resp *http.Response, err error) error {
	if errors.Is(err, errSourceFilterConflict) {
		return replaceResponse(resp, http.StatusBadRequest, []byte(err.Error()), "text/plain; charset=utf-8")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return replaceResponse(resp, http.StatusGatewayTimeout, []byte(http.StatusText(http.StatusGatewayTimeout)), "text/plain; charset=utf-8")
	}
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

const collectionFolderTemplate = `{
	"BackdropImageTags": [],
	"CanDelete": false,
	"CanDownload": false,
	"ChildCount": 1,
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

func hookViews(resp *http.Response) error {
	viewLibs := make([]Library, 0, len(config.Library))
	for _, lib := range config.Library {
		if lib.showInViews() {
			viewLibs = append(viewLibs, lib)
		}
	}
	if resp.StatusCode != http.StatusOK || len(viewLibs) == 0 && len(config.Hide) == 0 {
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
	directViews := hookViewsRe.MatchString(resp.Request.URL.Path) || hookSectionViewsRe.MatchString(resp.Request.URL.Path)
	page, hasPage := resp.Request.Context().Value(sectionViewsPageKey{}).(sectionViewsPage)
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
	if len(viewLibs) > 0 && serverID == "" {
		return nil
	}
	if !hasPage && len(visible) == len(items) && len(viewLibs) == 0 {
		return nil
	}
	combined := make([]json.RawMessage, 0, len(viewLibs)+len(visible))
	for _, lib := range viewLibs {
		encoded, err := buildVirtualCollectionFolderJSON(collectionFolderTemplate, lib, serverID)
		if err != nil {
			return err
		}
		combined = append(combined, encoded)
	}
	combined = append(combined, visible...)
	total := len(combined)
	result := combined
	if hasPage {
		start := page.startIndex
		if start > total {
			start = total
		}
		end := total
		if page.hasLimit && page.limit < end-start {
			end = start + page.limit
		}
		result = combined[start:end]
	}
	data["Items"], err = json.Marshal(result)
	if err != nil {
		return err
	}
	if _, ok := data["TotalRecordCount"]; ok {
		data["TotalRecordCount"] = json.RawMessage(strconv.Itoa(total))
	}
	newBody, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, newBody, "application/json")
}

func buildVirtualCollectionFolder(template string, lib Library, serverID string) (map[string]interface{}, error) {
	var item map[string]interface{}
	if err := json.Unmarshal([]byte(template), &item); err != nil {
		return nil, err
	}
	id := HashNameToID(lib.Name)
	item["Name"] = lib.Name
	item["SortName"] = lib.Name
	item["ForcedSortName"] = lib.Name
	item["Id"] = id
	item["ImageTags"] = map[string]string{"Primary": id}
	item["ServerId"] = serverID
	setVirtualCollectionType(item, lib.CollectionType)
	return item, nil
}

func buildVirtualCollectionFolderJSON(template string, lib Library, serverID string) (json.RawMessage, error) {
	item, err := buildVirtualCollectionFolder(template, lib, serverID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(item)
}

func requestLanguage(req *http.Request) string {
	if lang := strings.TrimSpace(queryValue(req.URL.Query(), "X-Emby-Language")); lang != "" {
		return lang
	}
	if lang := strings.TrimSpace(req.Header.Get("X-Emby-Language")); lang != "" {
		return lang
	}
	if lang := strings.TrimSpace(req.Header.Get("Accept-Language")); lang != "" {
		first, _, _ := strings.Cut(lang, ",")
		first, _, _ = strings.Cut(first, ";")
		return strings.TrimSpace(first)
	}
	return ""
}

func formatVirtualLatestSectionName(lib Library, lang string) string {
	name := strings.TrimSpace(lib.Name)
	if lib.Source.Type == sourceDailyPicks || strings.HasPrefix(name, "最新") || strings.HasPrefix(name, "最近") {
		return name
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(lang)), "en") {
		if strings.HasPrefix(strings.ToLower(name), "latest ") {
			return name
		}
		return "Latest " + name
	}
	return "最新" + name
}

func buildVirtualHomeSection(lib Library, latestTemplate json.RawMessage, serverID, lang string, allowParentless bool) (json.RawMessage, bool, error) {
	id := HashNameToID(lib.Name)
	var parentItem map[string]interface{}
	if lib.showInViews() {
		if serverID != "" {
			var err error
			parentItem, err = buildVirtualCollectionFolder(collectionFolderTemplate, lib, serverID)
			if err != nil {
				return nil, false, err
			}
		} else if !allowParentless {
			return nil, false, nil
		}
	}
	var vSec map[string]interface{}
	if len(latestTemplate) > 0 && json.Unmarshal(latestTemplate, &vSec) == nil && vSec != nil {
	} else {
		vSec = map[string]interface{}{
			"Monitor":               []string{"markplayed", "videoplayback"},
			"ItemTypes":             []string{},
			"ExcludedFolders":       []string{},
			"CardSizeOffset":        0,
			"IncludeNextUpInResume": true,
		}
	}
	for _, staleKey := range []string{
		"CollectionType", "CustomName", "Subtitle", "ViewType", "ImageType",
		"DisplayMode", "ScrollDirection", "ParentItem", "ParentId",
		"RefreshInterval", "SortBy", "SortOrder", "TextInfo", "PremiumFeature", "PremiumMessage",
	} {
		delete(vSec, staleKey)
	}
	queryObj := map[string]interface{}{
		"StudioIds":       []string{},
		"TagIds":          []string{},
		"GenreIds":        []string{},
		"CollectionTypes": []string{},
	}
	if lib.Source.Type != sourceDailyPicks {
		queryObj["IsPlayed"] = false
	}

	title := formatVirtualLatestSectionName(lib, lang)
	vSec["CardSizeOffset"] = 0
	if hs := lib.HomeSection; hs != nil {
		if hs.Title != "" {
			title = hs.Title
		}
		if hs.Subtitle != "" {
			vSec["Subtitle"] = hs.Subtitle
		}
		if hs.ViewType != "" {
			vSec["ViewType"] = hs.ViewType
		}
		if hs.ImageType != "" {
			vSec["ImageType"] = hs.ImageType
		}
		if hs.CardSizeOffset != nil {
			vSec["CardSizeOffset"] = *hs.CardSizeOffset
		}
		if hs.ScrollDirection != "" {
			vSec["ScrollDirection"] = hs.ScrollDirection
		}
		if hs.RefreshIntervalMs != nil {
			vSec["RefreshInterval"] = *hs.RefreshIntervalMs
		}
		if hs.SortBy != "" {
			vSec["SortBy"] = hs.SortBy
		}
		if hs.SortOrder != "" {
			vSec["SortOrder"] = hs.SortOrder
		}
		if hs.IsPlayed != nil {
			queryObj["IsPlayed"] = *hs.IsPlayed
		}
	}
	vSec["Name"] = title
	vSec["Id"] = "latestmedia_" + id
	vSec["SectionType"] = "latestmedia"
	if parentItem != nil {
		vSec["ParentItem"] = parentItem
		vSec["ParentId"] = id
	}
	vSec["Query"] = queryObj
	setVirtualCollectionType(vSec, lib.CollectionType)
	encoded, err := json.Marshal(vSec)
	if err != nil {
		return nil, false, err
	}
	return encoded, true, nil
}

func queryValuesFold(query url.Values, key string) []string {
	var out []string
	for name, values := range query {
		if strings.EqualFold(name, key) {
			out = append(out, values...)
		}
	}
	return out
}

func hookHomeSections(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK || !hasHomeSectionLibraries() && len(config.Hide) == 0 {
		return nil
	}
	// Never inject synthetic sections into Emby 4.10's Home Screen editor (isEditMode=true / 1).
	if rawEdit := strings.TrimSpace(queryValue(resp.Request.URL.Query(), "isEditMode")); rawEdit != "" {
		if editMode, err := strconv.ParseBool(rawEdit); err == nil && editMode {
			return nil
		}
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
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	body, err := decodeBodyByContentEncoding(raw, encoding)
	if err != nil {
		return nil
	}
	var sections []json.RawMessage
	if json.Unmarshal(body, &sections) != nil || len(sections) == 0 {
		return nil
	}

	type sectionMeta struct {
		SectionType    string
		CollectionType string
		ServerID       string `json:"ServerId"`
		ParentItem     struct {
			ServerID       string `json:"ServerId"`
			CollectionType string
		}
	}

	metas := make([]sectionMeta, len(sections))
	var serverID string
	var latestTemplate json.RawMessage
	firstLatestIdx := -1
	lastLatestIdx := -1
	for i, rawSec := range sections {
		if json.Unmarshal(rawSec, &metas[i]) != nil {
			return nil
		}
		if strings.EqualFold(metas[i].SectionType, "latestmedia") {
			if firstLatestIdx < 0 {
				firstLatestIdx = i
				latestTemplate = rawSec
			}
			lastLatestIdx = i
		}
		if serverID == "" {
			if metas[i].ParentItem.ServerID != "" {
				serverID = metas[i].ParentItem.ServerID
			} else if metas[i].ServerID != "" {
				serverID = metas[i].ServerID
			}
		}
	}
	hasLatestSection := firstLatestIdx >= 0

	displayModes := queryValuesFold(resp.Request.URL.Query(), "displayMode")
	var topLibs, beforeLatestLibs, afterLatestLibs, bottomLibs []Library
	for _, lib := range config.Library {
		if !lib.showInHomeSections() || !lib.matchesDisplayMode(displayModes) {
			continue
		}
		switch lib.homeSectionPosition() {
		case homePosTop:
			topLibs = append(topLibs, lib)
		case homePosAfterLatest:
			afterLatestLibs = append(afterLatestLibs, lib)
		case homePosBottom:
			bottomLibs = append(bottomLibs, lib)
		default:
			beforeLatestLibs = append(beforeLatestLibs, lib)
		}
	}
	if !hasLatestSection && len(topLibs) == 0 && len(bottomLibs) == 0 {
		return nil
	}

	hideAll := slices.Contains(config.Hide, "all")
	lang := requestLanguage(resp.Request)
	result := make([]json.RawMessage, 0, len(sections)+len(config.Library))
	insertedAny := false
	hiddenAny := false

	appendVirtual := func(libs []Library, allowParentless bool) error {
		for _, lib := range libs {
			encoded, ok, err := buildVirtualHomeSection(lib, latestTemplate, serverID, lang, allowParentless)
			if err != nil {
				return err
			}
			if ok {
				result = append(result, encoded)
				insertedAny = true
			}
		}
		return nil
	}

	if err := appendVirtual(topLibs, !hasLatestSection); err != nil {
		return err
	}
	for i, rawSec := range sections {
		meta := metas[i]
		if !strings.EqualFold(meta.SectionType, "latestmedia") {
			result = append(result, rawSec)
			continue
		}
		if i == firstLatestIdx {
			if err := appendVirtual(beforeLatestLibs, false); err != nil {
				return err
			}
		}
		collectionType := meta.CollectionType
		if collectionType == "" {
			collectionType = meta.ParentItem.CollectionType
		}
		if !hideAll && !slices.Contains(config.Hide, collectionType) {
			result = append(result, rawSec)
		} else {
			hiddenAny = true
		}
		if i == lastLatestIdx {
			if err := appendVirtual(afterLatestLibs, false); err != nil {
				return err
			}
		}
	}
	if err := appendVirtual(bottomLibs, !hasLatestSection); err != nil {
		return err
	}
	if !insertedAny && !hiddenAny {
		return nil
	}

	newBody, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return replaceResponse(resp, http.StatusOK, newBody, "application/json")
}
