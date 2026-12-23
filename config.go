package main

import (
	"fmt"
	"hash/fnv"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	EmbyServer string    `yaml:"emby_server"`
	LogLevel   string    `yaml:"log_level"`
	EmbyApiKey string    `yaml:"emby_api_key"`
	Hide       []string  `yaml:"hide"`
	Library    []Library `yaml:"library"`
}

type Library struct {
	Name           string               `yaml:"name"`
	CollectionType string               `yaml:"collection_type"`
	Source         LibrarySource        `yaml:"source"`
	Image          string               `yaml:"image"`
	HomeSection    *HomeSectionConfig   `yaml:"home_section"`
	UnknownFields  map[string]yaml.Node `yaml:",inline"`
}

type HomeSectionConfig struct {
	Enabled              *bool    `yaml:"enabled"`
	InViews              *bool    `yaml:"in_views"`
	Title                string   `yaml:"title"`
	Subtitle             string   `yaml:"subtitle"`
	ViewType             string   `yaml:"view_type"`
	Position             string   `yaml:"position"`
	ImageType            string   `yaml:"image_type"`
	MobileSpotlightImage string   `yaml:"mobile_spotlight_image"`
	CardSizeOffset       *int     `yaml:"card_size_offset"`
	ScrollDirection      string   `yaml:"scroll_direction"`
	DisplayModes         []string `yaml:"display_modes"`
	RefreshIntervalMs    *int     `yaml:"refresh_interval_ms"`
	SortBy               string   `yaml:"sort_by"`
	SortOrder            string   `yaml:"sort_order"`
	IsPlayed             *bool    `yaml:"is_played"`
}

type LibrarySource struct {
	Type   string        `yaml:"type"`
	ID     string        `yaml:"id"`
	Filter *SourceFilter `yaml:"filter"`
}

type SourceFilter struct {
	Type string `yaml:"type"`
	ID   string `yaml:"id"`
}

const (
	collectionMovies  = "movies"
	collectionTVShows = "tvshows"
	collectionMixed   = "mixed"

	sourceLibrary           = "library"
	sourceCollectionMembers = "collection_members"
	sourceDailyPicks        = "daily_picks"

	homePosTop          = "top"
	homePosBeforeLatest = "before_latest"
	homePosAfterLatest  = "after_latest"
	homePosBottom       = "bottom"

	minRefreshIntervalMs = 10000
)

func (f SourceFilter) queryKey() string {
	switch f.Type {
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

func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg Config
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, err
	}
	for i := range cfg.Library {
		if err := cfg.Library[i].validate(); err != nil {
			return nil, fmt.Errorf("library %q: %w", cfg.Library[i].Name, err)
		}
	}
	return &cfg, nil
}

func (l *Library) validate() error {
	for field := range l.UnknownFields {
		if field == "resource_id" || field == "resource_type" {
			return fmt.Errorf("replace resource_id and resource_type with source")
		}
		return fmt.Errorf("unknown field %q", field)
	}
	if strings.TrimSpace(l.Name) == "" {
		return fmt.Errorf("name is required")
	}
	switch l.CollectionType {
	case collectionMovies, collectionTVShows, collectionMixed:
	default:
		return fmt.Errorf("collection_type must be movies, tvshows, or mixed")
	}
	switch l.Source.Type {
	case sourceLibrary, sourceCollectionMembers, sourceDailyPicks:
	default:
		return fmt.Errorf("source.type must be library, collection_members, or daily_picks")
	}
	if !validSourceID(l.Source.ID) {
		return fmt.Errorf("source.id must be a single Emby ID")
	}
	if f := l.Source.Filter; f != nil {
		if l.Source.Type != sourceLibrary {
			return fmt.Errorf("source.filter is only valid with a library source")
		}
		if f.queryKey() == "" {
			return fmt.Errorf("source.filter.type must be tag, genre, studio, or person")
		}
		if !validSourceID(f.ID) {
			return fmt.Errorf("source.filter.id must be a single Emby ID")
		}
	}
	if l.HomeSection != nil {
		if err := l.HomeSection.validate(); err != nil {
			return fmt.Errorf("home_section: %w", err)
		}
	}
	return nil
}

func (h *HomeSectionConfig) validate() error {
	if h.Enabled != nil && !*h.Enabled && h.InViews != nil && !*h.InViews {
		return fmt.Errorf("enabled and in_views cannot both be false")
	}
	h.Title = strings.TrimSpace(h.Title)
	h.Subtitle = strings.TrimSpace(h.Subtitle)
	h.ViewType = strings.ToLower(strings.TrimSpace(h.ViewType))
	switch h.ViewType {
	case "", "cards", "spotlight", "buttons", "list":
	default:
		return fmt.Errorf("view_type must be cards, spotlight, buttons, or list")
	}
	h.Position = strings.ToLower(strings.TrimSpace(h.Position))
	switch h.Position {
	case "", homePosTop, homePosBeforeLatest, homePosAfterLatest, homePosBottom:
	default:
		return fmt.Errorf("position must be top, before_latest, after_latest, or bottom")
	}
	switch strings.ToLower(strings.TrimSpace(h.ImageType)) {
	case "":
		h.ImageType = ""
	case "primary":
		h.ImageType = "Primary"
	case "thumb":
		h.ImageType = "Thumb"
	default:
		return fmt.Errorf("image_type must be Primary or Thumb")
	}
	switch strings.ToLower(strings.TrimSpace(h.MobileSpotlightImage)) {
	case "":
		h.MobileSpotlightImage = ""
	case "primary":
		if h.ViewType != "spotlight" {
			return fmt.Errorf("mobile_spotlight_image is only valid when view_type is spotlight")
		}
		h.MobileSpotlightImage = "Primary"
	default:
		return fmt.Errorf("mobile_spotlight_image must be Primary")
	}
	if h.CardSizeOffset != nil && (*h.CardSizeOffset < -2 || *h.CardSizeOffset > 2) {
		return fmt.Errorf("card_size_offset must be between -2 and 2")
	}
	switch strings.ToLower(strings.TrimSpace(h.ScrollDirection)) {
	case "":
		h.ScrollDirection = ""
	case "horizontal":
		h.ScrollDirection = "Horizontal"
	case "vertical":
		h.ScrollDirection = "Vertical"
	default:
		return fmt.Errorf("scroll_direction must be Horizontal or Vertical")
	}
	if len(h.DisplayModes) > 0 {
		normalized := make([]string, 0, len(h.DisplayModes))
		for _, mode := range h.DisplayModes {
			m := strings.ToLower(strings.TrimSpace(mode))
			switch m {
			case "mobile", "desktop", "tv":
				normalized = append(normalized, m)
			default:
				return fmt.Errorf("display_modes entries must be mobile, desktop, or tv")
			}
		}
		h.DisplayModes = normalized
	}
	if h.RefreshIntervalMs != nil && *h.RefreshIntervalMs < minRefreshIntervalMs {
		return fmt.Errorf("refresh_interval_ms must be at least %d", minRefreshIntervalMs)
	}
	h.SortBy = strings.TrimSpace(h.SortBy)
	switch strings.ToLower(strings.TrimSpace(h.SortOrder)) {
	case "":
		h.SortOrder = ""
	case "ascending":
		h.SortOrder = "Ascending"
	case "descending":
		h.SortOrder = "Descending"
	default:
		return fmt.Errorf("sort_order must be Ascending or Descending")
	}
	return nil
}

func (l Library) showInViews() bool {
	return l.HomeSection == nil || l.HomeSection.InViews == nil || *l.HomeSection.InViews
}

func (l Library) showInHomeSections() bool {
	return l.HomeSection == nil || l.HomeSection.Enabled == nil || *l.HomeSection.Enabled
}

func (l Library) homeSectionPosition() string {
	if l.HomeSection != nil && l.HomeSection.Position != "" {
		return l.HomeSection.Position
	}
	return homePosBeforeLatest
}

func (l Library) useMobileSpotlightPrimary() bool {
	return l.HomeSection != nil && l.HomeSection.ViewType == "spotlight" && l.HomeSection.MobileSpotlightImage == "Primary"
}

func (l Library) matchesDisplayMode(rawDisplayModes []string) bool {
	if l.HomeSection == nil || len(l.HomeSection.DisplayModes) == 0 {
		return true
	}
	hasValue := false
	for _, raw := range rawDisplayModes {
		for _, token := range strings.Split(raw, ",") {
			t := strings.TrimSpace(token)
			if t == "" {
				continue
			}
			hasValue = true
			for _, allowed := range l.HomeSection.DisplayModes {
				if strings.EqualFold(t, allowed) {
					return true
				}
			}
		}
	}
	return !hasValue
}

func hasViewLibraries() bool {
	for _, lib := range config.Library {
		if lib.showInViews() {
			return true
		}
	}
	return false
}

func hasHomeSectionLibraries() bool {
	for _, lib := range config.Library {
		if lib.showInHomeSections() {
			return true
		}
	}
	return false
}

func validSourceID(id string) bool {
	return id != "" && !strings.ContainsAny(id, ",|") && strings.TrimSpace(id) == id
}

func HashNameToID(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	return strconv.FormatUint(uint64(h.Sum32()), 10)
}
