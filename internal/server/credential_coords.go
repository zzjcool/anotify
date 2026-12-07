package server

import (
	"net/url"
	"strings"
)

const sessionsPathPrefix = "/v1/auth/sessions/"

type coordKind int

const (
	coordPathPrefix coordKind = iota
	coordQueryParam
)

type credentialCoord struct {
	kind coordKind
	name string
	echo bool
}

var credentialCoords = []credentialCoord{
	{kind: coordPathPrefix, name: srcHookPathPrefix},
	{kind: coordPathPrefix, name: sessionsPathPrefix},
	{kind: coordQueryParam, name: "token"},
	{kind: coordQueryParam, name: "code"},
	{kind: coordQueryParam, name: "secret"},
	{kind: coordQueryParam, name: "registrationToken"},
	{kind: coordQueryParam, name: "access_token"},
}

func credentialCoordOf(kind coordKind, name string) *credentialCoord {
	for i := range credentialCoords {
		if credentialCoords[i].kind == kind && credentialCoords[i].name == name {
			return &credentialCoords[i]
		}
	}
	return nil
}

func redactLogPath(path string) string {
	for _, coord := range credentialCoords {
		if coord.kind != coordPathPrefix || coord.echo {
			continue
		}
		if strings.HasPrefix(path, coord.name) && len(path) > len(coord.name) {
			return coord.name + "***"
		}
	}
	return path
}

func redactLogQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		name, _, hasValue := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			decoded = name
		}
		coord := credentialCoordOf(coordQueryParam, decoded)
		if coord == nil || coord.echo {
			continue
		}
		if hasValue {
			parts[i] = name + "=***"
			continue
		}
		parts[i] = name
	}
	return strings.Join(parts, "&")
}
