local statePath = std.extVar('STATE_PATH');

// PROTOTYPE: demo.sh may launch several builders (BONANZA_DEMO_BUILDERS),
// numbered from zero. Builder 0 uses the original ports and paths.
local builderIndex = std.parseInt(std.extVar('BUILDER_INDEX'));
local builderSuffix = if builderIndex == 0 then '' else '_%d' % builderIndex;

{
  global: { diagnosticsHttpServer: {
    httpServers: [{
      listenAddresses: [if builderIndex == 0 then ':9980' else ':%d' % (9970 + builderIndex)],
      authenticationPolicy: { allow: {} },
    }],
    enablePrometheus: true,
    enablePprof: true,
  } },

  storageGrpcClient: {
    address: 'unix://%s/bonanza_storage_frontend.sock' % statePath,
  },

  parsedObjectPool: {
    cacheReplacementPolicy: 'LEAST_RECENTLY_USED',
    count: 1e6,
    sizeBytes: 1e9,
  },
  bufferedObjectsLimit: {
    count: 1e6,
    sizeBytes: 2e9,
  },
  bufferedObjectsCacheReplacementPolicy: 'LEAST_RECENTLY_USED',
  filePool: { blockDevice: { file: {
    path: statePath + '/bonanza_builder_filepool' + builderSuffix,
    sizeBytes: 1e9,
  } } },

  // Connection to the scheduler to run actions on workers.
  executionGrpcClient: {
    address: 'unix://%s/bonanza_scheduler_clients.sock' % statePath,
  },
  executionClientPrivateKey: |||
    -----BEGIN PRIVATE KEY-----
    MC4CAQAwBQYDK2VwBCIEIC/NAtKkG4U54eK681lDSjLihao6xb4f0Z7klOddF4wb
    -----END PRIVATE KEY-----
  |||,
  executionClientCertificateChain: |||
    -----BEGIN CERTIFICATE-----
    MIIBFjCByaADAgECAhQehgruMx6qQ/4f985cRD+3B5tBJDAFBgMrZXAwADAgFw0y
    NTA3MjExNDAwNDNaGA8yMDUyMTIwNjE0MDA0M1owADAqMAUGAytlcAMhAOXY2Z9C
    AQ0fEdGOBVNQNnpkSR/kDd6B/rvYogriKaTVo1MwUTAdBgNVHQ4EFgQUhxs9zWAB
    5Hk8jy6sNKZd8ykNcd0wHwYDVR0jBBgwFoAUhxs9zWAB5Hk8jy6sNKZd8ykNcd0w
    DwYDVR0TAQH/BAUwAwEB/zAFBgMrZXADQQC+/DhfeldkbnqWg0fBPV9HY39kL2lT
    253seXn65SwVp5Kryf9bfFEfF715YIrcQjsyg3EDD8jw+qQho5bZ/pMF
    -----END CERTIFICATE-----
  |||,

  // Connection to scheduler to pick up build requests from clients.
  remoteWorkerGrpcClient: {
    address: 'unix://%s/bonanza_scheduler_workers.sock' % statePath,
  },
  platformPrivateKeys: [
    |||
      -----BEGIN PRIVATE KEY-----
      MC4CAQAwBQYDK2VuBCIEIPANGDz3SIhhQJdIQ/7w4Uq9DYUwyH/fw36A1j2aviBW
      -----END PRIVATE KEY-----
    |||,
  ],
  clientCertificateVerifier: {
    // The first certificate is that of the client (bonanza_bazel).
    // PROTOTYPE: the second is the execution client certificate of
    // builders, so that a builder can submit fan-out tasks to other
    // builders.
    clientCertificateAuthorities: |||
      -----BEGIN CERTIFICATE-----
      MIIBFjCByaADAgECAhQlTQG2VhL0NaJ6YQNG1PTV9ToC9TAFBgMrZXAwADAgFw0y
      NTA3MjExMzU5NDVaGA8yMDUyMTIwNjEzNTk0NVowADAqMAUGAytlcAMhAAKWO7Ag
      zpOFze4lA2eNnk/pfBQPJWo89n8A3p6tbhx/o1MwUTAdBgNVHQ4EFgQUrxStcD6E
      18Zcj7250S3HUujNZW0wHwYDVR0jBBgwFoAUrxStcD6E18Zcj7250S3HUujNZW0w
      DwYDVR0TAQH/BAUwAwEB/zAFBgMrZXADQQDgJdQPpgGm+UDER+Kc/HzXJOyzWqAA
      sQ1zyHaR2bN9rxbDuTRSgsIZxvw/3UAyjEkwWz8uCI28kf2K+GWOcb0K
      -----END CERTIFICATE-----
      -----BEGIN CERTIFICATE-----
      MIIBFjCByaADAgECAhQehgruMx6qQ/4f985cRD+3B5tBJDAFBgMrZXAwADAgFw0y
      NTA3MjExNDAwNDNaGA8yMDUyMTIwNjE0MDA0M1owADAqMAUGAytlcAMhAOXY2Z9C
      AQ0fEdGOBVNQNnpkSR/kDd6B/rvYogriKaTVo1MwUTAdBgNVHQ4EFgQUhxs9zWAB
      5Hk8jy6sNKZd8ykNcd0wHwYDVR0jBBgwFoAUhxs9zWAB5Hk8jy6sNKZd8ykNcd0w
      DwYDVR0TAQH/BAUwAwEB/zAFBgMrZXADQQC+/DhfeldkbnqWg0fBPV9HY39kL2lT
      253seXn65SwVp5Kryf9bfFEfF715YIrcQjsyg3EDD8jw+qQho5bZ/pMF
      -----END CERTIFICATE-----
    |||,
    validationJmespathExpression: { expression: '`true`' },
    metadataExtractionJmespathExpression: { expression: '`{}`' },
  },
  workerId: { host: std.extVar('HOSTNAME'), builder: std.toString(builderIndex) },
  localEvaluationConcurrency: std.extVar('NCPU'),
  remoteEvaluationConcurrency: 100,
  uploadConcurrency: std.extVar('NCPU'),
  objectStoreConcurrency: std.extVar('NCPU'),
  cacheLookupResultIndirectionMaximumAge: '86400s',
  // Public key of bonanza_credential_service, whose statements of
  // which hosts a build may obtain credentials for are trusted.
  credentialAuthorizationPkixPublicKeys: ['MCowBQYDK2VwAyEAsxT1tU8LeU6wnvDG4mdh34MCBYJNM12XgYyw3VXk+mY='],

  maximumHoistedDependenciesCount: 64,
  // PoC F3: builder-local cache of resolved tags. Disabled unless the
  // demo is started with BONANZA_PROTO_F3=1.
  [if std.extVar('BONANZA_PROTO_F3') == '1' then 'tagResolutionCache']: {
    refreshInterval: '60s',
    refreshConcurrency: 16,
    maximumAge: '1800s',
    maximumEntries: 2000000,
  },
  cacheTagSignaturePrivateKey: |||
    -----BEGIN PRIVATE KEY-----
    MC4CAQAwBQYDK2VwBCIEIB02dlibU4cQ7kQaoTg3f4VeXtrM0aM5q6VYslB+1UNE
    -----END PRIVATE KEY-----
  |||,
}
