package main

import (
	"os"

	"github.com/grigory51/brigade/backend/internal/acpdaemon"
)

func main() {
	os.Exit(acpdaemon.Main("bench"))
}
