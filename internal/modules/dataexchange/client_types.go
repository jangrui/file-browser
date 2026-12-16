package dataexchange

import (
	"encoding/base64"
	"strings"
)

type tusClient struct {
	module *Module
}

func metadataHeader(filename, path string) string {
	encode := func(key, value string) string {
		return key + " " + base64.StdEncoding.EncodeToString([]byte(value))
	}
	return strings.Join([]string{
		encode("filename", filename),
		encode("path", path),
	}, ",")
}

func checksumHeader(sum [32]byte) string {
	return "sha256 " + base64.StdEncoding.EncodeToString(sum[:])
}

func decodeSHA256Bytes(raw []byte) [32]byte {
	var out [32]byte
	copy(out[:], raw)
	return out
}

func itemSourceName(item *Item) string {
	parts := strings.Split(item.RelativePath, "/")
	return parts[len(parts)-1]
}
