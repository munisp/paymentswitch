module github.com/payment-switch/go-services/recommended-features/qr-payments

go 1.24.0

require (
	github.com/google/uuid v1.6.0
	github.com/gorilla/mux v1.8.1
	github.com/payment-switch/go-services v0.0.0
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e
)

replace github.com/payment-switch/go-services => ../../go-services
