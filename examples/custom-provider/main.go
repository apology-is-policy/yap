// Command custom-provider is Yap built with an identity provider of its own.
package main

import (
	"github.com/apology-is-policy/yap"

	"example.org/custom-provider/myauth"
)

func main() { yap.MainFunc(myauth.New) }
