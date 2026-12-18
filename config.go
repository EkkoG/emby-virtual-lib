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
	UnknownFields  map[string]yaml.Node `yaml:",inline"`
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

	filterFavorite = "favorite"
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
	case filterFavorite:
		return "IsFavorite"
	default:
		return ""
	}
}

func (f SourceFilter) queryValue() string {
	if f.Type == filterFavorite {
		v := strings.ToLower(strings.TrimSpace(f.ID))
		if v == "" {
			return "true"
		}
		return v
	}
	return f.ID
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
	for _, lib := range cfg.Library {
		if err := lib.validate(); err != nil {
			return nil, fmt.Errorf("library %q: %w", lib.Name, err)
		}
	}
	return &cfg, nil
}

func (l Library) validate() error {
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
			return fmt.Errorf("source.filter.type must be tag, genre, studio, person, or favorite")
		}
		if f.Type == filterFavorite {
			v := strings.ToLower(strings.TrimSpace(f.ID))
			if v != "" && v != "true" && v != "false" {
				return fmt.Errorf("source.filter.id must be empty, true, or false for favorite filter")
			}
		} else if !validSourceID(f.ID) {
			return fmt.Errorf("source.filter.id must be a single Emby ID")
		}
	}
	return nil
}

func validSourceID(id string) bool {
	return id != "" && !strings.ContainsAny(id, ",|") && strings.TrimSpace(id) == id
}

func HashNameToID(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	return strconv.FormatUint(uint64(h.Sum32()), 10)
}
