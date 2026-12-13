local statePath = std.extVar('STATE_PATH');

// Clients and workers authenticate with JSON Web Tokens, whose "role"
// claim tells host policies apart. In this demo the tokens are issued
// by a fixed demo key, whose private part is stored in
// credential_service_jwt.key.pem. A real deployment would accept tokens issued by
// its identity providers instead, such as a CI system's OpenID Connect
// tokens for builds, and service account tokens or TLS client
// certificates for workers.
{
  global: { diagnosticsHttpServer: {
    httpServers: [{
      listenAddresses: [':9988'],
      authenticationPolicy: { allow: {} },
    }],
    enablePrometheus: true,
    enablePprof: true,
  } },

  grpcServers: [{
    // Used by bonanza_bazel to create grants for builds, and by
    // bonanza_fetcher and bonanza_worker to obtain credentials.
    listenPaths: [statePath + '/bonanza_credential_service.sock'],
    authenticationPolicy: { jwt: {
      jwksInline: { keys: [{
        kty: 'OKP',
        crv: 'Ed25519',
        x: '-sur2pGDg0xuDEFP0PIj562YUwFv5LT69tvRNAB3fgo',
        kid: 'bonanza-demo',
      }] },
      maximumCacheSize: 1000,
      cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
      claimsValidationJmespathExpression: { expression: "payload.iss == 'bonanza-demo'" },
      metadataExtractionJmespathExpression: { expression: '{private: {role: payload.role}}' },
    } },
  }],

  maximumGrantLifetime: '86400s',

  // Signs statements of which hosts a build may obtain credentials
  // for. bonanza_builder is configured with the corresponding public
  // key.
  authorizationSigningPrivateKey: |||
    -----BEGIN PRIVATE KEY-----
    MC4CAQAwBQYDK2VwBCIEIKrvPxhSnmr1+mZFdBOiquXIAWUUWoVY1/M+m134CcIL
    -----END PRIVATE KEY-----
  |||,

  hostPolicies: [{
    // Hosts for which credentials may be handed out. Credentials for
    // other hosts are never handed out.
    hosts: ['localhost', '127.0.0.1'],
    buildAuthorizer: { jmespathExpression: { expression: "authenticationMetadata.private.role == 'developer'" } },
    // Fetchers only access the URLs that builds ask them to. Workers
    // hand the credentials to the commands that they run, which is
    // why they only request them for the hosts that are listed in the
    // action. A real deployment should only permit this for workers
    // that isolate commands from each other, as any process that can
    // reach the build directory of a command can obtain its
    // credentials (see docs/command_credentials.md). It may also want
    // to use separate policies, so that workers can only obtain
    // credentials for a subset of the hosts.
    workerAuthorizer: { jmespathExpression: { expression: "contains(['fetcher', 'worker'], authenticationMetadata.private.role)" } },
  }],
}
