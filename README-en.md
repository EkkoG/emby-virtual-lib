# emby-virtual-lib

A reverse proxy for Emby that allows you to customize and inject virtual libraries, modify API responses, and provide custom images for libraries. The project is written in Go for easy deployment and integration with existing Emby servers.

[简体中文](./README.md) · **English**

## Features

- Inject virtual libraries into Emby views
- Support Docker deployment
- Support YAML configuration

## Configuration

Create a `config.yaml` file in the project root directory:

```yaml
emby_server: http://192.168.33.120:8096
log_level: info
emby_api_key: 1234567890
hide:
  - music
  - tvshows
  - movies
  - boxsets
  - playlists
library:
  - name: All Movies
    collection_type: movies
    source: {type: collection_members, id: "8960"}
    image: ./images/movie.png
  - name: All TV Shows
    collection_type: tvshows
    source: {type: collection_members, id: "8961"}
    image: ./images/tv.png
  - name: Tag
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: tag, id: "10247"}
  - name: Genre
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: genre, id: "246"}
  - name: Studio
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: studio, id: "10242"}
  - name: Actor
    collection_type: mixed
    source:
      type: library
      id: "12345"
      filter: {type: person, id: "10232"}
```

- `emby_server`: Your Emby server address
- `emby_api_key`: (optional, default: empty) If set, the program will fetch image from emby server automatically.
- `log_level`: (optional, default: info) Log level, options: `debug`, `info`, `warn`, `error`.
- `hide`: (optional, default: empty) If set, the program will hide the libraries in Emby views.
- `library`: List of virtual libraries to inject. Each library must include:
  - `name`: Display name of the library (must be unique)
  - `collection_type`: Required. Use `movies` for movie libraries, `tvshows` for series libraries, or `mixed` for mixed content or lists of episodes.
  - `source.type` and `source.id`: Required. Use the ID of an existing Emby library or collection. `library` searches the folders in a native library. `collection_members` reads the direct members of a native collection.
  - `source.filter`: Optional for `library`. Set the `type` to `tag`, `genre`, `studio`, or `person`. Set `id` to one Emby ID.
  - `image`: Optional path to a custom cover image.
  - `home_section`: (optional, primarily for Emby 4.10+ Home Sections) Customize home section placement and appearance:
    - `enabled` / `in_views`: Control visibility in 4.10 home sections and "My Media" tiles (both default `true`).
    - `title` / `subtitle`: Custom section title and subtitle.
    - `view_type`: `cards` (default), `spotlight`, `buttons`, or `list`.
    - `position`: `top`, `before_latest` (default), `after_latest`, or `bottom`.
    - `image_type`: `Primary` or `Thumb`.
    - `mobile_spotlight_image`: Valid only when `view_type: spotlight`. Set to `Primary` so phone clients render portrait `Primary` posters (preserving `Logo`) in Emby 4.10's portrait spotlight banner while desktop, tablet, and TV clients keep 16:9 backdrops.
    - `card_size_offset` (`-2`..`2`), `scroll_direction` (`Horizontal`/`Vertical`), `display_modes` (`mobile`/`desktop`/`tv`), `refresh_interval_ms` (`>= 10000`), `sort_by`, `sort_order`, `is_played`.

A TV library shows series by default. Use the original Emby item IDs to open seasons and episodes. Virtual lists and Latest show individual items. Collection grouping is available in native Emby views. A client filter that conflicts with the configured filter gives HTTP 400. Emby can return an empty list when you use `Ids` in a collection query. Use the original Emby item ID to open the item.

### Update an old configuration

Keep each entry's `name`, `collection_type`, and `image`. For `resource_type: collection` and `resource_id: 8960`, use `source: {type: collection_members, id: "8960"}`. For `resource_type: tag` and `resource_id: 10247`, use a `library` source with the verified native library ID and `filter: {type: tag, id: "10247"}`. Use the same steps for a genre, studio, or person filter.

Update the configuration when you update the image. The proxy rejects the old resource fields at startup. To roll back, use the previous image and its configuration.

## Build & Run

### Local (Go)

1. Install Go 1.23 or higher
2. Install dependencies:
   ```bash
   go mod tidy
   ```
3. Build:
   ```bash
   go build -o emby-virtual-lib .
   ```
4. Run:
   ```bash
   ./emby-virtual-lib
   ```

### Docker

1. Build the image:
   ```bash
   docker build -t emby-virtual-lib .
   ```
2. Run the container:
   ```bash
   docker run -d -p 8000:8000 --name emby-virtual-lib emby-virtual-lib
   ```

## Docker Compose Deployment

You can use Docker Compose to manage and deploy emby-virtual-lib more easily. Here is a sample `docker-compose.yml` file:

```yaml
version: '3.8'
services:
  emby-virtual-lib:
    image: ghcr.io/ekkog/emby-virtual-lib:main
    container_name: emby-virtual-lib
    ports:
      - "8000:8000"
    volumes:
      - ./config.yaml:/app/config.yaml
      - ./images:/app/images
    restart: unless-stopped
```

### Usage Steps

1. Make sure `config.yaml` and the `images` directory are ready in the project root.
2. Build and start the service:
   ```bash
   docker compose up -d
   ```
3. View logs:
   ```bash
   docker compose logs -f
   ```
4. Stop the service:
   ```bash
   docker compose down
   ```

### Notes

- `volumes` mounts the local config file and images directory into the container for customization and persistence.
- `restart: unless-stopped` ensures the service restarts automatically if it exits unexpectedly.
- You can modify `docker-compose.yml` to customize ports or other parameters as needed.

## Nginx Reverse Proxy Example

Only the APIs that need to be modified are proxied to this program, other APIs are forwarded directly to the original Emby server:

```nginx
upstream emby_virtual_lib {
    server 127.0.0.1:8000;
}

upstream emby_origin {
    server 192.168.33.120:8096;
}

server {
    listen 80;
    server_name your.domain.com;

        # only proxy /emby/Users/<id>/Views, /HomeSections, /Sections/.../Items, /Items, /Items/Latest to emby-virtual-lib
        location ~* /Users/[^/]+/(Views|HomeSections|Sections/[^/]+/Items|Items|Items/Latest) {
                proxy_pass http://emby_virtual_lib;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
        }

        # only proxy image to emby-virtual-lib
        location ~ /Items/[^/]+/Images/Primary {
                proxy_pass http://emby_virtual_lib;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
        }

	location / {
		proxy_pass http://emby_origin;
                proxy_redirect          off;
                proxy_buffering         off;
                proxy_set_header        Host                    $host;
                proxy_set_header        X-Real-IP               $remote_addr;
                proxy_set_header        X-Forwarded-For         $proxy_add_x_forwarded_for;
                proxy_set_header        X-Forwarded-Protocol    $scheme;
	}
}
```

## FAQ

**Q: How is the virtual library ID generated?**\
A: The ID is the FNV-1a hash (string) of the library name.

**Q: What image formats are supported?**\
A: Any image format that Go's `os.ReadFile` can read and return as a byte stream is supported (e.g., PNG, JPG, etc.).

**Q: How to add or remove a library?**\
A: Edit `config.yaml`, then restart the program or container.

**Q: How to view logs?**\
A: The program outputs logs to standard output. For Docker, use `docker logs emby-virtual-lib` to view logs.

## Recommended: Cirvel

If you use Plex, take a look at [Cirvel](https://cirvel.tidewren.com). It brings direct STRM playback, virtual libraries, media metadata enrichment, intro and credits improvements, Chinese cast and crew names, pinyin sorting, and Chinese search to Plex, making playback and library management easier. The Plex plugin in this repository also includes a link to Cirvel on its configuration page.

[![The Cirvel dashboard showing active playback sessions, media versions, and delivery methods](https://cirvel.tidewren.com/shots/dashboard.webp)](https://cirvel.tidewren.com)

## License

MIT
