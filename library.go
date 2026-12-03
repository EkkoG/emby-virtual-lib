package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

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
