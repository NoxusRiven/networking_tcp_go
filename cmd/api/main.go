package main

import (
	"fmt"
	"networking/tcp/internal/api"
	"networking/tcp/internal/config"
	"networking/tcp/internal/unsafe"
	"os"
)

func createApiUnsafe() *unsafe.APIGateway {
	api_gateway, err := unsafe.NewAPIGateway(fmt.Sprintf("%d", 12121))
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}

	return api_gateway
}

func createAPI(conf *config.Config) *api.APIGateway {
	apiNode, err := conf.FindNodeByName(config.API_CONF)
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}

	api_gateway, err := api.NewAPIGateway(fmt.Sprintf("%d", apiNode.Port))
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}

	return api_gateway
}

func main() {
	conf, err := config.ReadConfigFile()
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}

	//use flags to get data to api like address

	api_gateway := createAPI(conf)
	//api_gateway_unsafe := createApiUnsafe()

	addr, err := conf.FindAddrByNodeName(config.CONTROLLER_CONF)
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}

	//err = api_gateway_unsafe.Start(addr)
	err = api_gateway.Start(addr)
	if err != nil {
		fmt.Println("Error:", err)
		os.Exit(1)
	}
}
