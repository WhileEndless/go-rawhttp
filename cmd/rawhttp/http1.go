package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	raw "github.com/WhileEndless/go-rawhttp"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

func runHTTP1(ctx context.Context, cfg *Config, t *target, u *url.URL) error {
	opts, err := BuildOptions(cfg, t)
	if err != nil {
		return err
	}
	if cfg.RawResponse {
		sender := raw.NewSender()
		defer sender.Close()
		data, _, err := BuildRequest(cfg, t, u)
		if err != nil {
			return err
		}
		body, err := sender.DoRaw(ctx, data, opts)
		if err != nil {
			return err
		}
		defer body.Close()
		if cfg.OutputFile != "" && cfg.OutputFile != "-" {
			return copyFile(cfg.OutputFile, body)
		}
		_, err = io.Copy(os.Stdout, body)
		return err
	}
	requests := make([][]byte, len(cfg.RawRequests))
	remaining := cfg.MaxPipelineBytes
	for i, path := range cfg.RawRequests {
		limit := cfg.MaxRawRequestBytes
		if cfg.MaxPipelineBytes > 0 {
			if remaining == 0 {
				return rawerrors.NewValidationError(fmt.Sprintf("pipeline request %d exceeds total budget of %d bytes", i+1, cfg.MaxPipelineBytes))
			}
			if limit == 0 || limit > remaining {
				limit = remaining
			}
		}
		input, err := readRawInput(path, limit)
		if err != nil {
			return fmt.Errorf("pipeline request %d: %w", i+1, err)
		}
		data, err := prepareRawInput(input, cfg.RejectRawNormalization)
		if err != nil {
			return fmt.Errorf("pipeline request %d: %w", i+1, err)
		}
		if cfg.MaxPipelineBytes > 0 {
			remaining -= int64(max(len(input), len(data)))
			if remaining < 0 {
				return rawerrors.NewValidationError(fmt.Sprintf("pipeline request %d exceeds total budget of %d bytes", i+1, cfg.MaxPipelineBytes))
			}
		}
		requests[i] = data
	}
	if cfg.OutputDir != "" {
		if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
			return err
		}
	}
	pipe, err := raw.NewPipelineClient(opts, raw.PipelineConfig{RequireExactRequest: cfg.RejectRawNormalization})
	if err != nil {
		return err
	}
	defer pipe.Close()
	output := json.NewEncoder(os.Stdout)
	var firstErr, outputErr, fallbackErr error
	for i, res := range pipe.DoBatch(ctx, requests) {
		row := struct {
			Failure *txFailure `json:"failure,omitempty"`
			Index   int        `json:"index"`
			Status  int        `json:"status"`
			Bytes   int64      `json:"bytes"`
			Error   string     `json:"error,omitempty"`
		}{Index: i}
		if resp := res.Response; resp != nil {
			row.Status = resp.StatusCode
			row.Bytes = resp.RawBytes
			if cfg.OutputDir != "" {
				r, err := resp.Raw.Reader()
				if err == nil {
					err = copyFile(filepath.Join(cfg.OutputDir, fmt.Sprintf("%06d.http", i)), r)
					err = errors.Join(err, r.Close())
				}
				res.Err = errors.Join(res.Err, err)
			}
			res.Err = errors.Join(res.Err, resp.Close())
		}
		if res.Err != nil {
			row.Error = res.Err.Error()
			row.Failure = describeFailure(res.Err)
			if firstErr == nil {
				firstErr = res.Err
			}
		}
		if outputErr == nil {
			outputErr = output.Encode(row)
			if outputErr == nil {
				continue
			}
			fmt.Fprintf(os.Stderr, "rawhttp: pipeline report output: %v; remaining rows follow on stderr\n", outputErr)
			output = json.NewEncoder(os.Stderr)
		}
		if fallbackErr == nil {
			fallbackErr = output.Encode(row)
		}
	}
	if outputErr != nil {
		return errors.Join(outputErr, fallbackErr)
	}
	return firstErr
}

func copyFile(path string, r io.Reader) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}
