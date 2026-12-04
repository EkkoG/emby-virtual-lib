package main

import (
	"fmt"
	"hash/fnv"
	"os"
	"strconv"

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
	Name           string `yaml:"name"`
	ResourceID     string `yaml:"resource_id"`
	ResourceType   string `yaml:"resource_type"`
	CollectionType string `yaml:"collection_type"`
	Image          string `yaml:"image"`
}

const (
	collectionMovies  = "movies"
	collectionTVShows = "tvshows"
	collectionMixed   = "mixed"
)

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
	for _, lib := range cfg.Library {
		switch lib.CollectionType {
		case collectionMovies, collectionTVShows, collectionMixed:
		default:
			return nil, fmt.Errorf("library %q: collection_type must be movies, tvshows, or mixed", lib.Name)
		}
	}
	return &cfg, nil
}

func HashNameToID(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	return strconv.FormatUint(uint64(h.Sum32()), 10)
}
