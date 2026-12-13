local statePath = std.extVar('STATE_PATH');

// Both sockets assign fixed authentication metadata to whoever connects
// to them, so that host policies can tell clients and workers apart. A
// real deployment would authenticate them instead, for example using
// TLS client certificates.
{
  global: { diagnosticsHttpServer: {
    httpServers: [{
      listenAddresses: [':9988'],
      authenticationPolicy: { allow: {} },
    }],
    enablePrometheus: true,
    enablePprof: true,
  } },

  grpcServers: [
    {
      // Used by bonanza_bazel to create grants for builds.
      listenPaths: [statePath + '/bonanza_credential_service_clients.sock'],
      authenticationPolicy: { allow: { private: { role: 'developer' } } },
    },
    {
      // Used by bonanza_fetcher to obtain credentials.
      listenPaths: [statePath + '/bonanza_credential_service_workers.sock'],
      authenticationPolicy: { allow: { private: { role: 'fetcher' } } },
    },
  ],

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
    workerAuthorizer: { jmespathExpression: { expression: "authenticationMetadata.private.role == 'fetcher'" } },
  }],
}
