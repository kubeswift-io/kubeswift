package main

import (
	"os"

	"k8s.io/klog/v2/klogr"
	crlog "sigs.k8s.io/controller-runtime/pkg/log"
)

func main() {
	// Without a logger, controller-runtime prints a stack trace the first time
	// it has something to log.
	crlog.SetLogger(klogr.New())
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1) // cobra has printed it
	}
}
