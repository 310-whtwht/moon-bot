module github.com/moomoo-trading/tickrecorder

go 1.24.2

replace github.com/moomoo-trading/core => ../../packages/core

require (
	github.com/moomoo-trading/core v0.0.0
	github.com/shopspring/decimal v1.4.0
)

require github.com/gorilla/websocket v1.5.3 // indirect
