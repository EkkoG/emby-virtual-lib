package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
	log "github.com/sirupsen/logrus"
)

var badgerDB *badger.DB

const (
	generatedCoverCacheControl = "public, max-age=86400"
	defaultCoverCacheControl   = "public, max-age=60"
	coverWorkers               = 2
	coverJobTimeout            = 2 * time.Minute
)

var coverImageClient = &http.Client{Timeout: coverRequestTimeout}

func generateCovers(libraries []Library, generate func(*Library) error) {
	targets := make([]Library, 0, len(libraries))
	for _, lib := range libraries {
		if lib.showInViews() {
			targets = append(targets, lib)
		}
	}
	if len(targets) == 0 {
		return
	}
	start := time.Now()
	workers := min(coverWorkers, len(targets))
	jobs := make(chan Library)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for lib := range jobs {
				if err := generate(&lib); err != nil {
					log.Warn("getImage error: ", err)
				}
			}
		}()
	}
	for _, lib := range targets {
		jobs <- lib
	}
	close(jobs)
	wg.Wait()
	log.WithFields(log.Fields{
		"libraries": len(targets), "workers": workers, "duration_ms": time.Since(start).Milliseconds(),
	}).Info("cover startup tasks finished")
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
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), coverJobTimeout)
	defer cancel()

	items, err := getCoverItems(ctx, *lib, config.EmbyApiKey)
	if err != nil {
		return err
	}
	itemCount := len(items)
	log.WithFields(log.Fields{
		"candidates": itemCount, "lookup_ms": time.Since(start).Milliseconds(),
	}).Debug("cover candidates fetched")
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

	downloaded := 0
	downloadStart := time.Now()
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
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageUrl, nil)
		if err != nil {
			return errors.New("invalid cover image URL")
		}
		image, err := coverImageClient.Do(req)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("download cover image: %w", context.DeadlineExceeded)
			}
			return errors.New("failed to download cover image")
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
		downloaded++
	}
	if downloaded == 0 {
		return nil
	}
	renderStart := time.Now()
	cmd := exec.CommandContext(ctx, "uv", "run", "python", "cover_gen.py", lib.Name)
	cmd.Dir = "."
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("render cover: %w", ctx.Err())
		}
		return err
	}
	log.WithFields(log.Fields{
		"downloaded": downloaded, "download_ms": renderStart.Sub(downloadStart).Milliseconds(),
		"render_ms": time.Since(renderStart).Milliseconds(),
	}).Debug("cover generated")

	return badgerDB.Update(func(txn *badger.Txn) error {
		return txn.Set([]byte(lib.Name), []byte("1"))
	})
}
