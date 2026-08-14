package main

import (
	"context"
	"fmt"

	"github.com/Geze296/cps-platform-backend.git/internal/database"
)

func main() {
	fmt.Println("Server !!")
	_, err := database.NewPGPool(context.Background(), "postgres://postgres:root123@localhost:5432/cps?sslmode=disable")
	if err != nil {
		fmt.Println(err)
	} else {
		fmt.Println("Database Connected")
	}
}