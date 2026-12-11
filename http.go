package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

const (
	resourcePrefix = "/v0/resource/plugins/" + pluginID
	viewPath       = "/view"
	quotaPath      = "/api/quota"
)

//go:embed web/index.html
var dashboardPage []byte

type resourceRoute struct {
	Path string
	Menu string `json:",omitempty"`
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		cfg, err := parseConfig(request)
		if err != nil {
			return nil, err
		}
		dashboard.start(cfg)
		return okEnvelope(pluginRegistration())
	case "management.register":
		dashboard.resourcesReady()
		return okEnvelope(struct {
			Resources []resourceRoute `json:"resources"`
		}{Resources: []resourceRoute{
			{Path: viewPath, Menu: "Quota status"},
			{Path: quotaPath},
		}})
	case "management.handle":
		return handleManagement(request)
	default:
		return errorEnvelope("unknown_method", "Unknown plugin method"), nil
	}
}

func handleManagement(raw []byte) ([]byte, error) {
	var req struct {
		Method string
		Path   string
	}
	if json.Unmarshal(raw, &req) != nil {
		return nil, errors.New("Invalid management request")
	}
	headers := make(http.Header)
	headers.Set("Cache-Control", "no-store")
	resp := managementResponse{StatusCode: http.StatusOK, Headers: headers}
	if req.Method != http.MethodGet {
		resp.StatusCode = http.StatusMethodNotAllowed
		headers.Set("Allow", http.MethodGet)
		return okEnvelope(resp)
	}
	switch strings.TrimPrefix(req.Path, resourcePrefix) {
	case viewPath:
		headers.Set("Content-Type", "text/html; charset=utf-8")
		resp.Body = dashboardPage
	case quotaPath:
		headers.Set("Content-Type", "application/json; charset=utf-8")
		body, err := json.Marshal(dashboard.snapshot())
		if err != nil {
			return nil, errors.New("Could not encode quota snapshot")
		}
		resp.Body = body
	default:
		resp.StatusCode = http.StatusNotFound
	}
	return okEnvelope(resp)
}
