package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
)

type listPage struct {
	number int
	limit  int
}

func registerListPage(flags *flag.FlagSet) *listPage {
	page := &listPage{}
	flags.IntVar(&page.number, "page", 1, "page number")
	flags.IntVar(&page.limit, "limit", 10, "rows per page (1–100)")
	return page
}

func (page listPage) validate() error {
	if page.limit < 1 || page.limit > 100 {
		return errors.New("--limit must be between 1 and 100")
	}
	if page.number < 1 || page.number-1 > (math.MaxInt-page.limit)/page.limit {
		return errors.New("--page must be a valid positive integer")
	}
	return nil
}

func (page listPage) offset() int { return (page.number - 1) * page.limit }

func (page listPage) addQuery(path string) string {
	return fmt.Sprintf("%s&page=%d&limit=%d", path, page.number, page.limit)
}

func (page listPage) footer(count int, hasMore bool) {
	if hasMore {
		fmt.Printf("Page %d · %d rows · Next: --page %d --limit %d\n", page.number, count, page.number+1, page.limit)
		return
	}
	fmt.Printf("Page %d · %d rows\n", page.number, count)
}

type pagedItems[T any] struct {
	Items   []T  `json:"items"`
	HasMore bool `json:"has_more"`
}

func fetchDirectoryPage[T any](ctx context.Context, client profile, path string, page listPage) (pagedItems[T], error) {
	var result pagedItems[T]
	err := request(ctx, client, http.MethodGet, page.addQuery(path), nil, &result)
	var formatError *json.UnmarshalTypeError
	if errors.As(err, &formatError) && formatError.Value == "array" {
		return result, errors.New("the running Notily server does not support paginated lists; restart it with the updated server code")
	}
	return result, err
}
