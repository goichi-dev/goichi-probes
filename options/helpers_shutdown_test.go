package options

import (
	"context"
	"time"

	"github.com/goichi-dev/goichi"
)

func shutdown(app *goichi.App) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = app.Shutdown(ctx)
}
