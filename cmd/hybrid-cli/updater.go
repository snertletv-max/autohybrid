package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Если укажете постоянный адрес своего manifest.json здесь, Kirill будет проверять его из коробки у всех пользователей.
const DefaultUpdateManifestURL = ""

type Strategy struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	Args []string `json:"args"`
}

type StrategyPack struct {
	Version    int        `json:"version"`
	Strategies []Strategy `json:"strategies"`
}

type UpdateManifest struct {
	AppVersion        string     `json:"app_version"`
	DownloadURL       string     `json:"download_url"`
	Changelog         string     `json:"changelog"`
	StrategiesVersion int        `json:"strategies_version"`
	Strategies        []Strategy `json:"strategies"`
}

type UpdateCheckResult struct {
	CheckedAt         string     `json:"checked_at"`
	Error             string     `json:"error,omitempty"`
	AppUpdateAvail    bool       `json:"app_update_avail"`
	RemoteAppVersion  string     `json:"remote_app_version,omitempty"`
	DownloadURL       string     `json:"download_url,omitempty"`
	Changelog         string     `json:"changelog,omitempty"`
	StratUpdateAvail  bool       `json:"strat_update_avail"`
	RemoteStratVer    int        `json:"remote_strat_ver,omitempty"`
	RemoteStrategies  []Strategy `json:"-"`
	RemoteStratCount  int        `json:"remote_strat_count,omitempty"`
}

func defaultStrategyPack() StrategyPack {
	return StrategyPack{
		Version: 1,
		Strategies: []Strategy{
			{
				ID:   "alt-fake-multisplit-badseq",
				Name: "1. Универсальная (Fake + Multisplit + BadSeq)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=80", "--dpi-desync=fake,multisplit", "--dpi-desync-autottl=2", "--dpi-desync-fooling=md5sig", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,multisplit", "--dpi-desync-split-seqovl=652", "--dpi-desync-split-pos=2", "--dpi-desync-fooling=badseq", "--dpi-desync-repeats=6", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-fake-multidisorder-autottl",
				Name: "2. Агрессивная (Fake + Multidisorder + AutoTTL)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fake,multidisorder", "--dpi-desync-split-pos=1,midsld", "--dpi-desync-repeats=6", "--dpi-desync-fooling=badseq,md5sig", "--dpi-desync-fake-tls={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:   "alt-fakedsplit-ts",
				Name: "3. Мягкая (FakedSplit + BadSeq, без фейка)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=6", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=fakedsplit", "--dpi-desync-split-pos=1", "--dpi-desync-fooling=badseq", "--dpi-desync-repeats=6",
				},
			},
			{
				ID:   "alt-multisplit-seqovl",
				Name: "4. YouTube 16KB Fix (Multisplit + SeqOvl 681)",
				Args: []string{
					"--wf-tcp=80,443", "--wf-udp=443",
					"--filter-udp=443", "--dpi-desync=fake", "--dpi-desync-repeats=11", "--dpi-desync-fake-quic={BIN}/quic_initial_www_google_com.bin", "--new",
					"--filter-tcp=443", "--dpi-desync=multisplit", "--dpi-desync-split-seqovl=681", "--dpi-desync-split-pos=1", "--dpi-desync-split-seqovl-pattern={BIN}/tls_clienthello_www_google_com.bin",
				},
			},
			{
				ID:
