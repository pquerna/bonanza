#!/bin/sh
# Credential helper for bonanza_bazel (see --credential_helper) that
# identifies the user to the demo's bonanza_credential_service with a
# demo token that has the role "developer". A real deployment would
# return a token issued by its identity provider, such as the OpenID
# Connect token of a CI job.
#
# As the helper is configured without a scope, bonanza_bazel calls it
# for every URI for which it needs credentials, not just for the one of
# the credential service. The token is only returned if the URI in the request is the one of the
# credential service (the value of --credential_service), so that it
# is not sent to anyone else. For any other URI no credentials are
# returned.
set -eu
[ "$1" = get ] || { echo "unsupported command: $1" >&2; exit 1; }
case "$(cat)" in
*'"unix://'*'/bonanza_credential_service.sock"'*)
  echo '{"headers":{"Authorization":["Bearer eyJhbGciOiJFZERTQSIsInR5cCI6IkpXVCIsImtpZCI6ImJvbmFuemEtZGVtbyJ9.eyJpc3MiOiJib25hbnphLWRlbW8iLCJzdWIiOiJib25hbnphX2JhemVsIiwicm9sZSI6ImRldmVsb3BlciIsImV4cCI6NDEwMjQ0NDgwMH0.9lwbogB9bhnhjo084VdZvu4o8R7_kS_C9HPSD96-H8GaV84P_-F3HEeENUfXFND9NKF6o3ewEp8z-4sZohvvAA"]}}'
  ;;
*)
  echo '{}'
  ;;
esac
