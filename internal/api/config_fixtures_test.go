package api

import "github.com/gastownhall/gascity/internal/config"

func configuredAgent(base config.Agent, configure func(*config.Agent)) config.Agent {
	configure(&base)
	return base
}
