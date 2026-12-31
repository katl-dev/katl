package agentapi

// MaxMessageBytes is the largest gRPC message a katlc agent and its clients
// exchange. A newer client sends requests to agents of older releases, so this
// must never exceed what the oldest supported release accepts.
const MaxMessageBytes = 256 << 20
