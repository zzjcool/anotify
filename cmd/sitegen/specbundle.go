package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
)

var specBundleNames = []string{"resource.yaml", "events.yaml", "agent.yaml", "ingress.yaml", "auth.yaml"}

func writeSpecBundle(openapiDir, outPath string) error {
	return writeNamedSpecBundle(openapiDir, outPath, "server", "runtimeSpecBundle")
}

func writeNamedSpecBundle(openapiDir, outPath, pkgName, varName string) error {
	if outPath == "" || openapiDir == "" {
		return nil
	}
	if _, err := os.Stat(openapiDir); err != nil {
		if os.IsNotExist(err) {
			log.Printf("sitegen: WARN spec bundle skipped: %s does not exist", openapiDir)
			return nil
		}
		return err
	}
	raw := make(map[string][]byte, len(specBundleNames))
	for _, name := range specBundleNames {
		b, err := os.ReadFile(filepath.Join(openapiDir, name))
		if err != nil {
			return fmt.Errorf("sitegen spec bundle: %s: %w", name, err)
		}
		raw[name] = b
	}
	var buf bytes.Buffer
	buf.WriteString("package " + pkgName + "\n\nvar " + varName + " = map[string]string{\n")
	for _, name := range specBundleNames {
		var gz bytes.Buffer
		zw, err := gzip.NewWriterLevel(&gz, gzip.BestCompression)
		if err != nil {
			return err
		}
		if _, err := zw.Write(raw[name]); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		enc := base64.StdEncoding.EncodeToString(gz.Bytes())
		fmt.Fprintf(&buf, "\t%q: \"\" +\n", name)
		for len(enc) > 0 {
			n := 120
			if len(enc) < n {
				n = len(enc)
			}
			fmt.Fprintf(&buf, "\t\t%q +\n", enc[:n])
			enc = enc[n:]
		}
		buf.WriteString("\t\t\"\",\n")
	}
	buf.WriteString("}\n")
	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return err
	}
	if prev, err := os.ReadFile(outPath); err == nil && bytes.Equal(prev, formatted) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, formatted, 0o644)
}
