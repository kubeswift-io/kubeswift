package main

import "os"

func main() {
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1) // cobra has printed it
	}
}
