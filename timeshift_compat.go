package radigo

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yyoshiki41/go-radiko"
)

type stationStreamURLs struct {
	XMLName xml.Name          `xml:"urls"`
	URLs    []stationStreamURL `xml:"url"`
}

type stationStreamURL struct {
	Areafree          int    `xml:"areafree,attr"`
	Timefree          int    `xml:"timefree,attr"`
	PlaylistCreateURL string `xml:"playlist_create_url"`
}

func getTimeshiftChunklistCompat(ctx context.Context, client *radiko.Client, stationID string, prog *radiko.Prog, maxDuration time.Duration) ([]string, error) {
	endpoints, err := getTimeshiftPlaylistEndpoints(ctx, client, stationID)
	if err != nil {
		return nil, err
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no timefree playlist endpoint found from station stream metadata")
	}

	ft, err := time.ParseInLocation("20060102150405", prog.Ft, location)
	if err != nil {
		return nil, err
	}
	to, err := time.ParseInLocation("20060102150405", prog.To, location)
	if err != nil {
		return nil, err
	}
	if !to.After(ft) {
		return nil, fmt.Errorf("invalid program range: ft=%s to=%s", prog.Ft, prog.To)
	}
	// Prefer program metadata duration when available.
	if durSec, err := strconv.Atoi(prog.Dur); err == nil && durSec > 0 {
		metaEnd := ft.Add(time.Duration(durSec) * time.Second)
		if metaEnd.Before(to) || !to.After(ft) {
			to = metaEnd
		}
	}
	if maxDuration > 0 {
		limit := ft.Add(maxDuration)
		if limit.Before(to) {
			to = limit
		}
	}

	var errs []string
	for _, endpoint := range endpoints {
		seen := map[string]bool{}
		var chunklist []string
		for seek := ft; seek.Before(to); seek = seek.Add(15 * time.Second) {
			u, err := url.Parse(endpoint)
			if err != nil {
				errs = append(errs, fmt.Sprintf("invalid endpoint %q: %v", endpoint, err))
				continue
			}

			q := u.Query()
			q.Set("station_id", stationID)
			q.Set("start_at", prog.Ft)
			q.Set("ft", prog.Ft)
			q.Set("end_at", prog.To)
			q.Set("to", prog.To)
			q.Set("seek", seek.In(location).Format("20060102150405"))
			q.Set("preroll", "2")
			q.Set("l", "15")
			q.Set("lsid", randomLSIDCompat())
			q.Set("type", "b")
			u.RawQuery = q.Encode()

			req, err := http.NewRequest(http.MethodGet, u.String(), nil)
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			req = req.WithContext(ctx)
			req.Header.Set("pragma", "no-cache")
			req.Header.Set("X-Radiko-App", "pc_html5")
			req.Header.Set("X-Radiko-App-Version", "0.0.1")
			req.Header.Set("X-Radiko-User", "dummy_user")
			req.Header.Set("X-Radiko-Device", "pc")
			req.Header.Set("X-Radiko-AuthToken", client.AuthToken())
			req.Header.Set("X-Radiko-AreaId", client.AreaID())

			resp, err := client.Do(req)
			if err != nil {
				errs = append(errs, fmt.Sprintf("request failed (%s): %v", u.String(), err))
				continue
			}

			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				errs = append(errs, fmt.Sprintf("read body failed (%s): %v", u.String(), readErr))
				continue
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				errs = append(errs, fmt.Sprintf("%s -> %s", u.String(), resp.Status))
				continue
			}

			playlistURI, err := parseMasterPlaylistURI(string(body))
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s -> %v", u.String(), err))
				continue
			}

			chunks, err := radiko.GetChunklistFromM3U8(resolveURL(u.String(), playlistURI))
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s -> chunklist parse failed: %v", u.String(), err))
				continue
			}
			for _, c := range chunks {
				key := segmentKey(c)
				if !seen[key] {
					seen[key] = true
					chunklist = append(chunklist, c)
				}
			}
		}
		if len(chunklist) > 0 {
			return chunklist, nil
		}
	}
	return nil, fmt.Errorf(strings.Join(errs, " | "))
}

func getTimeshiftPlaylistEndpoints(ctx context.Context, client *radiko.Client, stationID string) ([]string, error) {
	streamURL := fmt.Sprintf("https://radiko.jp/v3/station/stream/pc_html5/%s.xml", stationID)
	req, err := http.NewRequest(http.MethodGet, streamURL, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("X-Radiko-AuthToken", client.AuthToken())
	req.Header.Set("X-Radiko-AreaId", client.AreaID())

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("station stream API failed: %s", resp.Status)
	}

	var data stationStreamURLs
	if err := xml.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}

	var endpoints []string
	seen := map[string]bool{}
	for _, u := range data.URLs {
		if u.Timefree != 1 {
			continue
		}
		if u.PlaylistCreateURL == "" || seen[u.PlaylistCreateURL] {
			continue
		}
		seen[u.PlaylistCreateURL] = true
		endpoints = append(endpoints, u.PlaylistCreateURL)
	}
	return endpoints, nil
}

func parseMasterPlaylistURI(body string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(body))
	expectURI := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			expectURI = true
			continue
		}
		if expectURI && !strings.HasPrefix(line, "#") {
			return line, nil
		}
	}
	if strings.Contains(body, "#EXTM3U") {
		return "", fmt.Errorf("master playlist uri not found")
	}
	return "", fmt.Errorf("invalid m3u8 body")
}

func resolveURL(baseURL, ref string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return ref
	}
	uri, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(uri).String()
}

func segmentKey(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Path != "" {
		return u.Path
	}
	return raw
}

func randomLSIDCompat() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b)
}
