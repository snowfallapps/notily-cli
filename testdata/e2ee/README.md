# Synthetic public interoperability fixtures

These fixtures contain intentionally public P-256 private scalars solely for
repeatable cross-language tests. They are not actual device/account keys and
must never be used in production. File fixtures contain synthetic test bytes.
The JOSE vectors use compact ES256 JWS followed by ECDH-ES+A256KW / A256GCM JWE.
The file vectors use RFC 8188 aes128gcm.
