package main

import (
	"encoding/csv"
	"encoding/json/v2"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
)

func burndown() error {
	params := url.Values{
		"query": {"fmt.Sprint(err)"},
		// Literal searches are faster and do not require escaping special
		// characters, regular expression searches are more powerful.
		"match_mode": {"literal"},
	}
	const jsonSearchAPI = "https://codesearch.debian.net/api/v1/search"
	req, err := http.NewRequest("GET", jsonSearchAPI+"?"+params.Encode(), nil)
	if err != nil {
		return err
	}
	// Tip for Debian Developers: Download a personal API key
	// from https://codesearch.debian.net/apikeys/ so that
	// you get your own resource limits instead of sharing with everyone.
	if apiKey := os.Getenv("DCS_APIKEY"); apiKey != "" {
		req.Header.Set("x-dcs-apikey", apiKey)
	}

	// Search through the full Debian Code Search corpus,
	// blocking until all results are available:
	log.Printf("querying Debian Code Search (%v)...\n", params)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if got, want := resp.StatusCode, http.StatusOK; got != want {
		return fmt.Errorf("unexpected HTTP status: %v", resp.Status)
	}
	var results []struct {
		Path string `json:"path"`
	}
	if err := json.UnmarshalRead(resp.Body, &results); err != nil {
		return err
	}

	// Print to stdout a CSV file with the path and number of occurrences:
	wr := csv.NewWriter(os.Stdout)
	if err := wr.Write([]string{"path", "number of occurrences"}); err != nil {
		return err
	}
	occurrences := make(map[string]int)
	for _, result := range results {
		occurrences[result.Path]++
	}
	for _, result := range results {
		o, ok := occurrences[result.Path]
		if !ok {
			continue
		}
		// Print one CSV record per path:
		delete(occurrences, result.Path)
		if err := wr.Write([]string{result.Path, strconv.Itoa(o)}); err != nil {
			return err
		}
	}
	wr.Flush()
	return wr.Error()
}

func main() {
	if err := burndown(); err != nil {
		log.Fatal(err)
	}
}
