// Command gen writes the trigram N mismatch fixtures. Run it in a v1.6.0
// worktree, see ../README.md: Encode refuses the damaged index since #146.
package main

import (
	"log"
	"os"
	"path/filepath"

	gin "github.com/amikos-tech/ami-gin"
)

var docs = []string{
	`{"s": "hello world", "t": "alpha beta"}`,
	`{"s": "other text", "t": "gamma"}`,
	`{"s": "日本語テキスト", "t": "alphabet"}`,
	`{"s": "hello again", "t": "delta"}`,
}

var sValues = []string{"hello world", "other text", "日本語テキスト", "hello again"}

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: gen OUTPUT_DIR")
	}

	damaged, pathID := build()
	damaged.TrigramIndexes[pathID].N = 4
	write("legacy-n3to4.gin", damaged)

	padded, pathID := build()
	ti := gin.MustNewTrigramIndex(len(docs), gin.WithPadding("$"))
	for rgID, value := range sValues {
		ti.Add(value, rgID)
	}
	padded.TrigramIndexes[pathID] = ti
	write("legacy-padded.gin", padded)
}

// build returns an index with one document per row group and the path ID of $.s.
func build() (*gin.GINIndex, uint16) {
	builder, err := gin.NewBuilder(gin.DefaultConfig(), len(docs))
	if err != nil {
		log.Fatal(err)
	}
	for i, doc := range docs {
		if err := builder.AddDocument(gin.DocID(i), []byte(doc)); err != nil {
			log.Fatal(err)
		}
	}
	idx := builder.Finalize()
	for _, entry := range idx.PathDirectory {
		if entry.PathName == "$.s" {
			return idx, entry.PathID
		}
	}
	log.Fatal("no path $.s")
	return nil, 0
}

func write(name string, idx *gin.GINIndex) {
	encoded, err := gin.Encode(idx)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(os.Args[1], name), encoded, 0o644); err != nil {
		log.Fatal(err)
	}
}
