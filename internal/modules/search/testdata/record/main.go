// Command record embeds the texts of a search fixture with a live embeddings
// server and writes them, with their vectors, as a test fixture.
//
//	go run ./internal/modules/search/testdata/record \
//	  -in internal/modules/search/testdata/meeting_case.input.json \
//	  -out internal/modules/search/testdata/meeting_case.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"time"

	"archio/internal/embeddings"
)

type input struct {
	Query  string `json:"query"`
	Chunks []struct {
		Text     string `json:"text"`
		Relevant bool   `json:"relevant"`
	} `json:"chunks"`
}

type chunk struct {
	Text     string    `json:"text"`
	Relevant bool      `json:"relevant"`
	Vector   []float32 `json:"vector"`
}

type output struct {
	Query       string    `json:"query"`
	QueryVector []float32 `json:"queryVector"`
	Chunks      []chunk   `json:"chunks"`
}

func main() {
	url := flag.String("url", "http://127.0.0.1:8081", "embeddings server base URL")
	in := flag.String("in", "", "input JSON: {query, chunks:[{text, relevant}]}")
	out := flag.String("out", "", "output fixture path")
	flag.Parse()

	raw, err := os.ReadFile(*in)
	if err != nil {
		log.Fatal(err)
	}
	var src input
	if err := json.Unmarshal(raw, &src); err != nil {
		log.Fatal(err)
	}
	texts := []string{src.Query}
	for _, c := range src.Chunks {
		texts = append(texts, c.Text)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	vecs, err := embeddings.New(embeddings.Config{BaseURL: *url}).Embed(ctx, texts)
	if err != nil {
		log.Fatal(err)
	}
	res := output{Query: src.Query, QueryVector: vecs[0]}
	for i, c := range src.Chunks {
		res.Chunks = append(res.Chunks, chunk{Text: c.Text, Relevant: c.Relevant, Vector: vecs[i+1]})
	}
	b, err := json.Marshal(res)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("wrote %s: %d chunks, %d dimensions", *out, len(res.Chunks), len(res.QueryVector))
}
