*** Settings ***
Documentation       Router tests

Resource            ../../resources/common.resource
Resource            ../../resources/oc.resource
Resource            ../../resources/ostree-health.resource
Resource            ../../resources/microshift-network.resource
Resource            ../../resources/router.resource
Variables           configs.py

Suite Setup         Setup Suite With Namespace
Suite Teardown      Teardown Suite With Namespace
Test Teardown       Remove Router Config Live

Test Tags           slow


*** Variables ***
${NS_OWNERSHIP_1}                   ${EMPTY}
${NS_OWNERSHIP_2}                   ${EMPTY}
${ALTERNATIVE_HTTP_PORT}            8000
${ALTERNATIVE_HTTPS_PORT}           8001
${HOSTNAME}                         hello-microshift.cluster.local
${FAKE_LISTEN_IP}                   99.99.99.99
${FAKE_LISTEN_IP_ADDED}             ${FALSE}
${ROUTER_ERROR_CODE_CONFIGMAP}      assets/network/router-error-configmap.yaml


*** Test Cases ***
Router Namespace Ownership
    [Documentation]    Test InterNamespaceAllow configuration options in
    ...    Router admission policy.
    [Setup]    Run Keywords
    ...    Setup Namespaces
    ...    Setup Hello MicroShift Pods In Multiple Namespaces

    Drop In MicroShift Config Hot Reload
    ...    ${OWNERSHIP_STRICT}
    ...    10-router-${NAMESPACE}
    ...    ingress.routeAdmissionPolicy.namespaceOwnership
    Wait For Router Ready
    Wait Until Keyword Succeeds    60x    1s
    ...    Http Port Should Be Open    ${HTTP_PORT}
    Wait Until Keyword Succeeds    60x    2s
    ...    Router Should Allow Exactly One Namespace

    Remove Router Config Live
    Wait Until Keyword Succeeds    60x    1s
    ...    Http Port Should Be Open    ${HTTP_PORT}
    Wait Until Keyword Succeeds    60x    2s
    ...    Access Hello Microshift Success    ${HTTP_PORT}    path=/${NS_OWNERSHIP_1}
    Wait Until Keyword Succeeds    60x    2s
    ...    Access Hello Microshift Success    ${HTTP_PORT}    path=/${NS_OWNERSHIP_2}

    [Teardown]    Run Keywords
    ...    Remove Router Config Live
    ...    AND    Delete Namespaces

Router Disabled
    [Documentation]    Disable the router and check the namespace does not exist.
    [Setup]    Drop In MicroShift Config Hot Reload    ${ROUTER_REMOVED}    10-router-${NAMESPACE}    ingress.status

    Oc Wait    namespace/openshift-ingress    --for=delete --timeout=300s
    #TODO need to wait for the router to go off and also remove hte config at the end.

Router Exposure Configuration
    [Documentation]    Test custom ports and custom listening addresses.
    [Setup]    Run Keywords
    ...    Drop In MicroShift Config Hot Reload    ${ROUTER_EXPOSE_FULL}    10-router-${NAMESPACE}
    ...    AND    Wait For Router Ready
    ...    AND    Add Fake IP To NIC

    Wait Until Keyword Succeeds    60x    2s
    ...    Internal Router Port Should Be Open    10.44.0.0    ${ALTERNATIVE_HTTP_PORT}    http
    Wait Until Keyword Succeeds    60x    2s
    ...    Internal Router Port Should Be Open    10.44.0.0    ${ALTERNATIVE_HTTPS_PORT}    https
    # This IP is added to the configured interface after the live config change.
    # The load balancer must pick it up dynamically.
    Wait Until Keyword Succeeds    60x    2s
    ...    Internal Router Port Should Be Open    ${FAKE_LISTEN_IP}    ${ALTERNATIVE_HTTP_PORT}    http

    [Teardown]    Run Keywords
    ...    Remove Router Config Live
    ...    AND    Remove Fake IP From NIC

Router Verify Tuning Configuration
    [Documentation]    Test ingress tuning configuration.
    [Setup]    Drop In MicroShift Config Hot Reload    ${ROUTER_TUNING_CONFIG}    10-router-${NAMESPACE}
    Wait For Router Ready

    Router Pod Env Should Have Value    ROUTER_BUF_SIZE    5556
    Router Pod Env Should Have Value    ROUTER_MAX_REWRITE_SIZE    8000
    Router Pod Env Should Have Value    ROUTER_BACKEND_CHECK_INTERVAL    4s
    Router Pod Env Should Have Value    ROUTER_DEFAULT_CLIENT_TIMEOUT    20s
    Router Pod Env Should Have Value    ROUTER_CLIENT_FIN_TIMEOUT    1500ms
    Router Pod Env Should Have Value    ROUTER_DEFAULT_SERVER_TIMEOUT    40s
    Router Pod Env Should Have Value    ROUTER_DEFAULT_SERVER_FIN_TIMEOUT    2s
    Router Pod Env Should Have Value    ROUTER_DEFAULT_TUNNEL_TIMEOUT    90m
    Router Pod Env Should Have Value    ROUTER_INSPECT_DELAY    6s
    Router Pod Env Should Have Value    ROUTER_THREADS    3
    Router Pod Env Should Have Value    ROUTER_MAX_CONNECTIONS    60000
    Router Pod Env Should Have Value    ROUTER_SET_FORWARDED_HEADERS    Never
    Router Pod Env Should Have Value    ROUTER_HTTP_IGNORE_PROBES    true
    Router Pod Env Should Have Value    ROUTER_DONT_LOG_NULL    true
    Router Pod Env Should Have Value    ROUTER_ENABLE_COMPRESSION    true
    Router Pod Env Should Have Value    ROUTER_COMPRESSION_MIME    text/html application/*
    Router Pod Env Should Have Value    ROUTER_DISABLE_HTTP2    false

Router Verify Security Configuration
    [Documentation]    Test ingress security configuration.
    [Setup]    Run Keywords
    ...    Wait For Router Ready
    ...    AND    Create Custom Resources
    ...    AND    Drop In MicroShift Config Hot Reload    ${ROUTER_SECURITY_CONFIG}    10-router-${NAMESPACE}
    ...    AND    Wait For Router Ready

    Router Pod Env Should Have Value    ROUTER_ALLOW_WILDCARD_ROUTES    true
    Router Pod Env Should Have Value    ROUTER_MUTUAL_TLS_AUTH    required
    Router Pod Env Should Have Value    ROUTER_MUTUAL_TLS_AUTH_CA    /etc/pki/tls/client-ca/ca-bundle.pem
    Router Pod Env Should Have Value    ROUTER_CIPHERS    ECDHE-RSA-AES256-GCM-SHA384:DHE-RSA-AES256-GCM-SHA384
    Router Pod Env Should Have Value    ROUTER_CIPHERSUITES    TLS_CHACHA20_POLY1305_SHA256
    Router Pod Env Should Have Value    SSL_MIN_VERSION    TLSv1.3
    Router Pod Env Should Have Value    ROUTER_MUTUAL_TLS_AUTH_FILTER    (?:route-custom.apps.example.com)
    Pod Volume Should Contain Secret    default-certificate    router-certs-custom

    [Teardown]    Run Keywords
    ...    Remove Router Config Live
    ...    AND    Delete Custom CA Secret

Router Verify Access Logging Configuration Container
    [Documentation]    Test ingress access logging configuration.
    [Setup]    Run Keywords
    ...    Wait For Router Ready
    ...    AND    Oc Apply    -f ${ROUTER_ERROR_CODE_CONFIGMAP}
    ...    AND    Drop In MicroShift Config Hot Reload    ${ROUTER_ACCESS_LOGGING_CONFIG}    10-router-${NAMESPACE}
    ...    AND    Wait For Router Ready

    Router Pod Env Should Have Value    ROUTER_SYSLOG_ADDRESS    /var/lib/rsyslog/rsyslog.sock
    Router Pod Env Should Have Value    ROUTER_LOG_LEVEL    info
    Router Pod Env Should Have Value    ROUTER_LOG_MAX_LENGTH    2000
    Router Pod Env Should Have Value    ROUTER_SYSLOG_FORMAT    "some-format"
    Router Pod Env Should Have Value    ROUTER_CAPTURE_HTTP_REQUEST_HEADERS    header1:11
    Router Pod Env Should Have Value    ROUTER_CAPTURE_HTTP_RESPONSE_HEADERS    header2:12
    Router Pod Env Should Have Value    ROUTER_CAPTURE_HTTP_COOKIE    cookie=:20
    Router Pod Env Should Have Value    ROUTER_ERRORFILE_503    /var/lib/haproxy/errorfiles/error-page-503.http
    Router Pod Env Should Have Value    ROUTER_ERRORFILE_404    /var/lib/haproxy/errorfiles/error-page-404.http
    Check Access Logs    some-format

    [Teardown]    Run Keywords
    ...    Remove Router Config Live
    ...    AND    Oc Delete    -f ${ROUTER_ERROR_CODE_CONFIGMAP} --ignore-not-found

Router Verify Access Logging Configuration Syslog
    [Documentation]    Test ingress access logging configuration.
    [Setup]    Drop In MicroShift Config Hot Reload    ${ROUTER_ACCESS_LOGGING_CONFIG_SYSLOG}    10-router-${NAMESPACE}
    Wait For Router Ready

    Router Pod Env Should Have Value    ROUTER_SYSLOG_ADDRESS    1.2.3.4:9000
    Router Pod Env Should Have Value    ROUTER_LOG_LEVEL    info
    Router Pod Env Should Have Value    ROUTER_LOG_MAX_LENGTH    1000
    Router Pod Env Should Have Value    ROUTER_LOG_FACILITY    local7


*** Keywords ***
Router Should Allow Exactly One Namespace
    [Documentation]    Check that exactly one namespace can serve requests for the shared host.
    ${result_1}=    Run Keyword And Return Status
    ...    Access Hello Microshift Success    ${HTTP_PORT}    path=/${NS_OWNERSHIP_1}
    ${result_2}=    Run Keyword And Return Status
    ...    Access Hello Microshift Success    ${HTTP_PORT}    path=/${NS_OWNERSHIP_2}
    Should Not Be Equal    ${result_1}    ${result_2}

Setup Namespaces
    [Documentation]    Configure the required namespaces for namespace ownership tests.
    VAR    ${NS_OWNERSHIP_1}=    ${NAMESPACE}-ownership-1    scope=SUITE
    VAR    ${NS_OWNERSHIP_2}=    ${NAMESPACE}-ownership-2    scope=SUITE
    Create Namespace    ${NS_OWNERSHIP_1}
    Create Namespace    ${NS_OWNERSHIP_2}

Delete Namespaces
    [Documentation]    Remove namespace ownership namespaces.
    Remove Namespace    ${NS_OWNERSHIP_1}
    Remove Namespace    ${NS_OWNERSHIP_2}

Setup Hello MicroShift Pods In Multiple Namespaces
    [Documentation]    Create and expose hello microshift pods in two namespaces.
    Create Hello MicroShift Pod    ns=${NS_OWNERSHIP_1}
    Create Hello MicroShift Pod    ns=${NS_OWNERSHIP_2}
    Expose Hello MicroShift    ${NS_OWNERSHIP_1}
    Expose Hello MicroShift    ${NS_OWNERSHIP_2}
    Oc Expose    svc hello-microshift --hostname ${HOSTNAME} --path /${NS_OWNERSHIP_1} -n ${NS_OWNERSHIP_1}
    Oc Expose    svc hello-microshift --hostname ${HOSTNAME} --path /${NS_OWNERSHIP_2} -n ${NS_OWNERSHIP_2}

Http Port Should Be Open
    [Documentation]    Connect to the router and expect a response using http. A 503 response means the router
    ...    is up but no routes are configured for the requested path.
    [Arguments]    ${port}
    Access Hello MicroShift No Route    ${port}

Port Should Be Closed
    [Documentation]    Try to connect to the router and expect a failure when connecting.
    [Arguments]    ${port}
    ${rc}    ${ignore_out}    ${ignore_err}=    Access Hello MicroShift    ${port}
    # 7 is the error code for connection refused when using curl.
    Should Be Equal As Integers    ${rc}    7

Internal Router Port Should Be Open
    [Documentation]    Test whether the given router port is open from within MicroShift's host
    ...    using the given IP address.
    [Arguments]    ${router_ip}    ${port}    ${scheme}=http
    ${stdout}    ${stderr}    ${rc}=    SSHLibrary.Execute Command
    ...    curl -I -k ${scheme}://${router_ip}:${port}
    ...    sudo=False    return_rc=True    return_stderr=True    return_stdout=True
    Log Many    ${stdout}    ${stderr}
    Should Be Equal As Integers    0    ${rc}
    Should Match Regexp    ${stdout}    HTTP.*503

Add Fake IP To NIC
    [Documentation]    Add the given IP to the given NIC temporarily.
    [Arguments]    ${ip_address}=${FAKE_LISTEN_IP}    ${nic_name}=br-ex
    ${stdout}    ${stderr}    ${rc}=    SSHLibrary.Execute Command
    ...    ip address add ${ip_address}/32 dev ${nic_name}
    ...    sudo=True    return_rc=True    return_stderr=True    return_stdout=True
    Log Many    ${stdout}    ${stderr}
    Should Be Equal As Integers    0    ${rc}
    VAR    ${FAKE_LISTEN_IP_ADDED}=    ${TRUE}    scope=TEST

Remove Fake IP From NIC
    [Documentation]    Remove the given IP from the given NIC.
    [Arguments]    ${ip_address}=${FAKE_LISTEN_IP}    ${nic_name}=br-ex
    IF    not $FAKE_LISTEN_IP_ADDED    RETURN
    ${stdout}    ${stderr}    ${rc}=    SSHLibrary.Execute Command
    ...    ip address delete ${ip_address}/32 dev ${nic_name}
    ...    sudo=True    return_rc=True    return_stderr=True    return_stdout=True
    Log Many    ${stdout}    ${stderr}
    Should Be Equal As Integers    0    ${rc}

Pod Volume Should Contain Secret
    [Documentation]    Check if pod volume exists by Name
    [Arguments]    ${volume_name}    ${expected_value}
    ${actual}=    Get Router Pod JsonPath    .spec.volumes[?(@.name=="${volume_name}")].secret.secretName
    Should Be Equal As Strings    ${actual}    ${expected_value}

Create Custom Resources
    [Documentation]    Copy Default certs to custom
    Run With Kubeconfig
    ...    oc get secret router-certs-default -n openshift-ingress -oyaml | sed 's/name: .*/name: router-certs-custom/' | oc create -f - -oyaml | true
    Run With Kubeconfig    oc extract configmap/openshift-service-ca.crt --to=/tmp/ --confirm
    Run With Kubeconfig
    ...    oc create configmap router-ca-certs-custom -n openshift-ingress --from-file=ca-bundle.pem=/tmp/service-ca.crt --dry-run -o yaml | oc apply -f -

Delete Custom CA Secret
    [Documentation]    Delete the router's custom certificate and CA bundle.
    Oc Delete    secret/router-certs-custom -n openshift-ingress --ignore-not-found
    Oc Delete    configmap/router-ca-certs-custom -n openshift-ingress --ignore-not-found

Check Access Logs
    [Documentation]    Send traffic through the router to generate access log entries,
    ...    then verify the pattern appears in the logs container output.
    [Arguments]    ${pattern}
    Access Hello Microshift    ${HTTP_PORT}
    Wait Until Keyword Succeeds    10x    2s
    ...    Access Logs Should Contain    ${pattern}

Access Logs Should Contain
    [Documentation]    Check that the router's access logs contain the given pattern.
    [Arguments]    ${pattern}
    ${logs}=    Oc Logs    deployment/router-default -c logs    openshift-ingress
    Should Contain    ${logs}    ${pattern}
