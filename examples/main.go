package main

import (
	"GoGameServer/examples/rooms"
	"GoGameServer/examples/text"
	"GoGameServer/src/cmd"
	"GoGameServer/src/game/demo"
	"GoGameServer/src/run"
	"GoGameServer/src/service_game"
	"GoGameServer/src/service_proxy"
)

func main() {
	cmd.ExecuteWithServices(map[string]run.ServiceFactory{
		"game": func(name string, id int) (run.Server, error) {
			server := service_game.NewGameServer(name, id)
			if err := demo.Register(server); err != nil {
				return nil, err
			}
			return server, rooms.RegisterRooms(server, demo.VerifyLocalPlayer)
		},
		"proxy": func(name string, id int) (run.Server, error) {
			server := service_proxy.NewServiceProxy(name, id)
			return server, server.RegisterBusinessOperation(text.Service, text.NormalizeOperation)
		},
		text.Service: func(name string, id int) (run.Server, error) {
			return text.NewServer(name, id), nil
		},
	})
}
