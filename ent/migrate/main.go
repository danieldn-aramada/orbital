//go:build ignore

// Command main writes orbital's versioned PostgreSQL migrations into
// ent/migrate/migrations. Run it through the Makefile:
//
//	make migration name=<name>      diff the ent schema against the directory
//	make migration-new name=<name>  empty file for hand-written SQL
//	make migration-hash             rehash atlas.sum after editing a file
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"text/template"

	atlas "ariga.io/atlas/sql/migrate"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql/schema"
	_ "github.com/lib/pq"

	"github.com/armada/orbital/ent/migrate"
)

const dirPath = "ent/migrate/migrations"

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: main.go diff <name> | new <name> | hash")
	}
	dir, err := atlas.NewLocalDir(dirPath)
	if err != nil {
		log.Fatalf("open %s: %v", dirPath, err)
	}
	switch cmd := os.Args[1]; cmd {
	case "diff":
		name := arg(2)
		devURL := os.Getenv("MIGRATE_DEV_URL")
		if devURL == "" {
			log.Fatal("MIGRATE_DEV_URL is not set")
		}
		err = schema.Diff(context.Background(), devURL, name, migrate.Tables,
			schema.WithDir(dir),
			schema.WithMigrationMode(schema.ModeReplay),
			schema.WithDialect(dialect.Postgres),
			schema.WithFormatter(upOnly()),
			// A removed field must appear as a reviewed DROP, not vanish from the diff.
			schema.WithDropColumn(true),
			schema.WithDropIndex(true),
		)
	case "new":
		name := fmt.Sprintf("%s_%s.up.sql", atlas.NewVersion(), arg(2))
		if err = dir.WriteFile(name, nil); err == nil {
			err = rehash(dir)
			fmt.Println(dirPath + "/" + name)
		}
	case "hash":
		err = rehash(dir)
	default:
		log.Fatalf("unknown command %q", cmd)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func arg(i int) string {
	if len(os.Args) <= i || os.Args[i] == "" {
		log.Fatal("a migration name is required")
	}
	return os.Args[i]
}

// upOnly writes golang-migrate's file naming with no .down.sql: orbital rolls forward only.
func upOnly() atlas.Formatter {
	funcs := template.FuncMap{"now": atlas.NewVersion}
	f, err := atlas.NewTemplateFormatter(
		template.Must(template.New("").Funcs(funcs).Parse(
			"{{ with .Version }}{{ . }}{{ else }}{{ now }}{{ end }}{{ with .Name }}_{{ . }}{{ end }}.up.sql")),
		template.Must(template.New("").Funcs(funcs).Parse(
			`{{ range .Changes }}{{ with .Comment }}-- {{ println . }}{{ end }}{{ printf "%s;\n" .Cmd }}{{ end }}`)),
	)
	if err != nil {
		log.Fatal(err)
	}
	return f
}

func rehash(dir *atlas.LocalDir) error {
	sum, err := dir.Checksum()
	if err != nil {
		return err
	}
	return atlas.WriteSumFile(dir, sum)
}
