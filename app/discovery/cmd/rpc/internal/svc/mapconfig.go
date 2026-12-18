package svc

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// MapSettings is startup configuration owned by Discovery. It is never
// returned verbatim: MapConfig builds the public projection from it.
type MapSettings struct {
	Provider         string
	ServiceProvider  string
	DefaultCity      string
	DefaultAdcode    string
	CenterLatitude   float64
	CenterLongitude  float64
	AmapJSKey        string
	AmapSecurityCode string
	AmapWebKey       string
	TileURL          string
	Attribution      string
	// AmapAllowed mirrors MAP_AMAP_CACHE_ALLOWED / cache.amap_allowed. It is
	// false by default: without an explicit authorization decision the
	// provider response cache stores nothing (request coalescing and quotas
	// still apply).
	AmapAllowed bool
	DistrictTTL time.Duration
	SearchTTL   time.Duration
	CityTTL     time.Duration
	RouteTTL    time.Duration
}

type mapFileSettings struct {
	Provider         string        `json:"provider"`
	ServiceProvider  string        `json:"map_service_provider"`
	DefaultCity      string        `json:"default_city"`
	DefaultAdcode    string        `json:"default_adcode"`
	DefaultLatitude  *float64      `json:"default_latitude"`
	DefaultLongitude *float64      `json:"default_longitude"`
	JSKey            string        `json:"amap_js_key"`
	SecurityCode     string        `json:"amap_security_code"`
	WebKey           string        `json:"amap_web_service_key"`
	TileURL          *string       `json:"tile_url"`
	Attribution      *string       `json:"attribution"`
	Cache            *mapFileCache `json:"cache"`
}

type mapFileCache struct {
	AmapAllowed     *bool `json:"amap_allowed"`
	DistrictTTLSecs *int  `json:"district_ttl_seconds"`
	SearchTTLSecs   *int  `json:"search_ttl_seconds"`
	CityTTLSecs     *int  `json:"city_ttl_seconds"`
	RouteTTLSecs    *int  `json:"route_ttl_seconds"`
}

func loadMapSettings(path string) (MapSettings, error) {
	settings := MapSettings{
		Provider:        "leaflet",
		ServiceProvider: "amap",
		DefaultCity:     "桂林市",
		DefaultAdcode:   "450300",
		CenterLatitude:  25.274,
		CenterLongitude: 110.290,
		TileURL:         "https://tile.openstreetmap.org/{z}/{x}/{y}.png",
		Attribution:     "© OpenStreetMap contributors",
		AmapAllowed:     false,
		DistrictTTL:     time.Hour,
		SearchTTL:       time.Minute,
		CityTTL:         10 * time.Minute,
		RouteTTL:        time.Minute,
	}
	if path == "" {
		path = "configs/map.local.json"
	}
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return MapSettings{}, fmt.Errorf("read map config: %w", err)
	}
	if err == nil {
		var file mapFileSettings
		if err := json.Unmarshal(body, &file); err != nil {
			return MapSettings{}, fmt.Errorf("invalid map config JSON: %w", err)
		}
		if strings.TrimSpace(file.Provider) != "" {
			settings.Provider = strings.TrimSpace(file.Provider)
		}
		if strings.TrimSpace(file.ServiceProvider) != "" {
			settings.ServiceProvider = strings.TrimSpace(file.ServiceProvider)
		}
		if strings.TrimSpace(file.DefaultCity) != "" {
			settings.DefaultCity = strings.TrimSpace(file.DefaultCity)
		}
		if strings.TrimSpace(file.DefaultAdcode) != "" {
			settings.DefaultAdcode = strings.TrimSpace(file.DefaultAdcode)
		}
		if file.DefaultLatitude != nil {
			settings.CenterLatitude = *file.DefaultLatitude
		}
		if file.DefaultLongitude != nil {
			settings.CenterLongitude = *file.DefaultLongitude
		}
		settings.AmapJSKey = strings.TrimSpace(file.JSKey)
		settings.AmapSecurityCode = strings.TrimSpace(file.SecurityCode)
		settings.AmapWebKey = strings.TrimSpace(file.WebKey)
		if file.TileURL != nil {
			settings.TileURL = *file.TileURL
		}
		if file.Attribution != nil {
			settings.Attribution = *file.Attribution
		}
		if file.Cache != nil {
			if file.Cache.AmapAllowed != nil {
				settings.AmapAllowed = *file.Cache.AmapAllowed
			}
			applyTTLSeconds(&settings.DistrictTTL, file.Cache.DistrictTTLSecs)
			applyTTLSeconds(&settings.SearchTTL, file.Cache.SearchTTLSecs)
			applyTTLSeconds(&settings.CityTTL, file.Cache.CityTTLSecs)
			applyTTLSeconds(&settings.RouteTTL, file.Cache.RouteTTLSecs)
		}
	}
	overrideString(&settings.Provider, "MAP_PROVIDER")
	overrideString(&settings.ServiceProvider, "MAP_SERVICE_PROVIDER")
	overrideString(&settings.DefaultCity, "MAP_DEFAULT_CITY")
	overrideString(&settings.DefaultAdcode, "MAP_DEFAULT_ADCODE")
	overrideString(&settings.AmapJSKey, "AMAP_JS_KEY")
	overrideString(&settings.AmapSecurityCode, "AMAP_SECURITY_CODE")
	overrideString(&settings.AmapWebKey, "AMAP_WEB_SERVICE_KEY")
	overrideString(&settings.TileURL, "MAP_TILE_URL")
	overrideString(&settings.Attribution, "MAP_ATTRIBUTION")
	if value, ok := os.LookupEnv("MAP_AMAP_CACHE_ALLOWED"); ok {
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return MapSettings{}, fmt.Errorf("MAP_AMAP_CACHE_ALLOWED must be true or false")
		}
		settings.AmapAllowed = parsed
	}
	if err := overrideTTLSeconds(&settings.DistrictTTL, "MAP_DISTRICT_TTL_SECONDS"); err != nil {
		return MapSettings{}, err
	}
	if err := overrideTTLSeconds(&settings.SearchTTL, "MAP_SEARCH_TTL_SECONDS"); err != nil {
		return MapSettings{}, err
	}
	if err := overrideTTLSeconds(&settings.CityTTL, "MAP_CITY_TTL_SECONDS"); err != nil {
		return MapSettings{}, err
	}
	if err := overrideTTLSeconds(&settings.RouteTTL, "MAP_ROUTE_TTL_SECONDS"); err != nil {
		return MapSettings{}, err
	}
	if value, ok := os.LookupEnv("MAP_DEFAULT_LATITUDE"); ok {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return MapSettings{}, fmt.Errorf("MAP_DEFAULT_LATITUDE must be a coordinate")
		}
		settings.CenterLatitude = parsed
	}
	if value, ok := os.LookupEnv("MAP_DEFAULT_LONGITUDE"); ok {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return MapSettings{}, fmt.Errorf("MAP_DEFAULT_LONGITUDE must be a coordinate")
		}
		settings.CenterLongitude = parsed
	}
	if settings.Provider == "" {
		settings.Provider = "leaflet"
	}
	if settings.ServiceProvider == "" {
		settings.ServiceProvider = "amap"
	}
	if settings.Provider != "leaflet" && settings.Provider != "amap" {
		return MapSettings{}, fmt.Errorf("MAP_PROVIDER must be leaflet or amap")
	}
	if settings.Provider == "amap" && settings.AmapJSKey == "" {
		return MapSettings{}, fmt.Errorf("AMAP_JS_KEY is required for amap")
	}
	if settings.ServiceProvider != "amap" && settings.ServiceProvider != "local" && settings.ServiceProvider != "hybrid" {
		return MapSettings{}, fmt.Errorf("MAP_SERVICE_PROVIDER must be local, amap or hybrid")
	}
	return settings, nil
}

func overrideString(target *string, name string) {
	if value, ok := os.LookupEnv(name); ok {
		*target = strings.TrimSpace(value)
	}
}

func applyTTLSeconds(target *time.Duration, seconds *int) {
	if seconds != nil && *seconds > 0 {
		*target = time.Duration(*seconds) * time.Second
	}
}

func overrideTTLSeconds(target *time.Duration, name string) error {
	value, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return fmt.Errorf("%s must be a positive number of seconds", name)
	}
	*target = time.Duration(parsed) * time.Second
	return nil
}
