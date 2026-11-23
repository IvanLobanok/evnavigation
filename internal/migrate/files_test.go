package migrate

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"testing"
)

// Набор файлов migrations/ проверяется до запуска приложения: golang-migrate отвергает дубликаты версий и дыры
// только при старте (то есть в CI на шаге migrate-up или при запуске контейнера), а этот тест ловит их в go test.
func TestMigrationFiles_AreConsistent(t *testing.T) {
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}

	name := regexp.MustCompile(`^(\d+)_([a-z0-9_]+)\.(up|down)\.sql$`)
	type key struct {
		version int
		dir     string
	}
	seen := map[key]string{}
	versions := map[int]bool{}

	for _, e := range entries {
		m := name.FindStringSubmatch(e.Name())
		if m == nil {
			t.Errorf("%s: имя не подходит под шаблон NNNNNN_name.up.sql / NNNNNN_name.down.sql", e.Name())
			continue
		}
		v, _ := strconv.Atoi(m[1])
		k := key{v, m[3]}
		if prev, dup := seen[k]; dup {
			t.Errorf("версия %d (%s) занята дважды: %s и %s", v, m[3], prev, e.Name())
		}
		seen[k] = e.Name()
		versions[v] = true
	}

	var all []int
	for v := range versions {
		all = append(all, v)
		if _, ok := seen[key{v, "up"}]; !ok {
			t.Errorf("версия %d: нет .up.sql", v)
		}
		if _, ok := seen[key{v, "down"}]; !ok {
			t.Errorf("версия %d: нет .down.sql (откат невозможен)", v)
		}
	}
	sort.Ints(all)
	for i, v := range all {
		if v != i+1 {
			t.Errorf("версии должны идти подряд с 1 без пропусков: на месте %d стоит %d", i+1, v)
			break
		}
	}
}
