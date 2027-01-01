package auth

import "os"

// Office web Copilot first-party client (verified working with ChatHub via browser PKCE).
// The default authority is multi-tenant so any supported Microsoft account can sign in.
// Device-code/FOCI client can still be forced via M365_CLIENT_ID.
const DefaultClientID = "c0ab8ce9-e9a0-42e7-b064-33d422df41f1"
const FOCIClientID = "d3590ed6-52b3-4102-aeff-aad2292ab01c"
const DefaultAuthority = "https://login.microsoftonline.com/common"
const DefaultRedirectURI = "https://login.microsoftonline.com/common/oauth2/nativeclient"
const DefaultScope = "openid profile offline_access https://substrate.office.com/sydney/.default"

// Consumer (Microsoft 365 Personal / Family / Premium via copilot.com) defaults.
const ConsumerMSATenantID = "9188040d-6c67-4c5b-b112-36a304b66dad"
const ConsumerChatTenantID = "84df9e7f-e9f6-40af-b435-aaaaaaaaaaaa"
const ConsumerAuthorityURL = "https://login.microsoftonline.com/" + ConsumerMSATenantID
const ConsumerScopeDefault = "openid profile offline_access https://substrate.office.com/sydney/v2/.default"
const ConsumerOrigin = "https://copilot.com"
const ConsumerLicenseType = "Free"
const ConsumerScenario = "OfficeWebFreeConsumerCopilot"
const ConsumerBrokerID = "4765445b-32c6-49b0-83e6-1d93765276ca"
const ConsumerBrokerRedir = "https://copilot.com/spalanding"
const ConsumerChatRedir = "brk-multihub://outlook.office.com"

func ConsumerAuthority() string {
	if v := os.Getenv("M365_CONSUMER_AUTHORITY"); v != "" {
		return v
	}
	return ConsumerAuthorityURL
}

func ConsumerScope() string {
	if v := os.Getenv("M365_CONSUMER_SCOPE"); v != "" {
		return v
	}
	return ConsumerScopeDefault
}

func ConsumerAuthorizeEndpoint() string {
	if v := os.Getenv("M365_CONSUMER_AUTHORIZE_ENDPOINT"); v != "" {
		return v
	}
	return ConsumerAuthority() + "/oauth2/v2.0/authorize"
}

func ConsumerTokenEndpoint() string {
	if v := os.Getenv("M365_CONSUMER_TOKEN_ENDPOINT"); v != "" {
		return v
	}
	return ConsumerAuthority() + "/oauth2/v2.0/token"
}

func IsConsumerTenant(tid string) bool {
	return tid == ConsumerMSATenantID || tid == ConsumerChatTenantID
}

func ClientID() string {
	if v := os.Getenv("M365_BROWSER_CLIENT_ID"); v != "" {
		return v
	}
	if v := os.Getenv("M365_CLIENT_ID"); v != "" {
		return v
	}
	return DefaultClientID
}

func Authority() string {
	if v := os.Getenv("M365_BROWSER_AUTHORITY"); v != "" {
		return v
	}
	if v := os.Getenv("M365_AUTHORITY"); v != "" {
		return v
	}
	return DefaultAuthority
}

func RedirectURI() string {
	if v := os.Getenv("M365_BROWSER_REDIRECT_URI"); v != "" {
		return v
	}
	if v := os.Getenv("M365_REDIRECT_URI"); v != "" {
		return v
	}
	return DefaultRedirectURI
}

func Scope() string {
	if v := os.Getenv("M365_BROWSER_SCOPE"); v != "" {
		return v
	}
	if v := os.Getenv("M365_SCOPE"); v != "" {
		return v
	}
	return DefaultScope
}

func DeviceClientID() string {
	if v := os.Getenv("M365_DEVICE_CLIENT_ID"); v != "" {
		return v
	}
	if v := os.Getenv("M365_CLIENT_ID"); v != "" {
		return v
	}
	return FOCIClientID
}

func DeviceAuthority() string {
	if v := os.Getenv("M365_DEVICE_AUTHORITY"); v != "" {
		return v
	}
	if v := os.Getenv("M365_AUTHORITY"); v != "" {
		return v
	}
	return DefaultAuthority
}

func DeviceScope() string {
	if v := os.Getenv("M365_DEVICE_SCOPE"); v != "" {
		return v
	}
	if v := os.Getenv("M365_SCOPE"); v != "" {
		return v
	}
	return DefaultScope
}

func AuthorizeEndpoint() string {
	if v := os.Getenv("M365_AUTHORIZE_ENDPOINT"); v != "" {
		return v
	}
	return Authority() + "/oauth2/v2.0/authorize"
}

func TokenEndpoint() string {
	if v := os.Getenv("M365_TOKEN_ENDPOINT"); v != "" {
		return v
	}
	return Authority() + "/oauth2/v2.0/token"
}

func DeviceCodeEndpoint() string {
	if v := os.Getenv("M365_DEVICE_ENDPOINT"); v != "" {
		return v
	}
	return DeviceAuthority() + "/oauth2/v2.0/devicecode"
}

func DeviceTokenEndpoint() string {
	if v := os.Getenv("M365_DEVICE_TOKEN_ENDPOINT"); v != "" {
		return v
	}
	return DeviceAuthority() + "/oauth2/v2.0/token"
}
