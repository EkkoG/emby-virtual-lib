package main

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/dgraph-io/badger/v4"
	log "github.com/sirupsen/logrus"
)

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

	http.Handle("/", newEmbyProxy(target))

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
