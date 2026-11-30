*** Settings ***
Documentation       Tests for applying and rejecting TLS policy changes while MicroShift is running

Library             Collections
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource

Suite Setup         Setup
Suite Teardown      Teardown
Test Setup          Begin TLS Reload Test

Test Tags           slow    tls-configuration


*** Variables ***
${TLS_12_CUSTOM_CIPHER}             SEPARATOR=\n
...                                 apiServer:
...                                 \ \ tls:
...                                 \ \ \ \ cipherSuites:
...                                 \ \ \ \ - TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256
...                                 \ \ \ \ minVersion: VersionTLS12
${TLS_13_MIN_VERSION}               SEPARATOR=\n
...                                 apiServer:
...                                 \ \ tls:
...                                 \ \ \ \ minVersion: VersionTLS13
${TLS_INVALID_CIPHER}               SEPARATOR=\n
...                                 apiServer:
...                                 \ \ tls:
...                                 \ \ \ \ cipherSuites:
...                                 \ \ \ \ - TLS_INVALID_CIPHER
...                                 \ \ \ \ minVersion: VersionTLS12
${TLS_INVALID_VERSION}              SEPARATOR=\n
...                                 apiServer:
...                                 \ \ tls:
...                                 \ \ \ \ cipherSuites:
...                                 \ \ \ \ - TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256
...                                 \ \ \ \ minVersion: VersionTLSInvalid
${APISERVER_ETCD_CLIENT_CERT}       /var/lib/microshift/certs/etcd-signer/apiserver-etcd-client
@{TLS_12_CIPHERS}
...                                 TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256
...                                 TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
@{TLS_13_CIPHERS}
...                                 TLS_AES_128_GCM_SHA256
...                                 TLS_AES_256_GCM_SHA384
...                                 TLS_CHACHA20_POLY1305_SHA256
${TLS_RELOAD_DROP_IN}               ${EMPTY}
@{TLS_RELOAD_SERVICES}
...                                 etcd
...                                 infrastructure-services-manager
...                                 kube-apiserver
...                                 kube-controller-manager
...                                 kube-scheduler
...                                 kubelet
...                                 route-controller-manager


*** Test Cases ***
Custom TLS 1_2 configuration
    [Documentation]    Live-reload TLS 1.2 with a custom cipher and verify endpoint behavior.
    Apply TLS Policy    ${TLS_12_CUSTOM_CIPHER}    VersionTLS12    @{TLS_12_CIPHERS}
    MicroShift Should Still Be Ready
    # The custom cipher and the AES fallback must both work with TLS 1.2.
    Check TLS Endpoints    -tls1_2 -cipher ECDHE-RSA-CHACHA20-POLY1305    Ciphersuite: ECDHE-RSA-CHACHA20-POLY1305
    Check TLS Endpoints    -tls1_2 -cipher ECDHE-RSA-AES128-GCM-SHA256    Ciphersuite: ECDHE-RSA-AES128-GCM-SHA256
    Check TLS Endpoints    -tls1_2 -cipher ECDHE-RSA-AES256-GCM-SHA384    alert handshake failure    expected_rc=1
    Check TLS Endpoints    -tls1_3 -ciphersuites TLS_AES_128_GCM_SHA256    Ciphersuite: TLS_AES_128_GCM_SHA256
    [Teardown]    Restore TLS Policy Live

Custom TLS 1_3 configuration
    [Documentation]    Live-reload TLS 1.3 and verify supported ciphers and TLS 1.2 rejection.
    Apply TLS Policy    ${TLS_13_MIN_VERSION}    VersionTLS13    @{TLS_13_CIPHERS}
    MicroShift Should Still Be Ready
    FOR    ${cipher}    IN    @{TLS_13_CIPHERS}
        Check TLS Endpoints    -tls1_3 -ciphersuites ${cipher}    Ciphersuite: ${cipher}
    END
    Check TLS Endpoints    -tls1_2    alert protocol version    expected_rc=1
    [Teardown]    Restore TLS Policy Live

TLS Config: Unsupported Cipher Suite
    [Documentation]    Reject an unsupported cipher suite at runtime and keep serving the original policy.
    Invalid TLS Policy Should Be Rejected
    ...    ${TLS_INVALID_CIPHER}
    ...    unsupported cipher suite TLS_INVALID_CIPHER for TLS version VersionTLS12

TLS Config: Invalid TLS Version
    [Documentation]    Reject an invalid minimum TLS version at runtime and keep serving the original policy.
    Invalid TLS Policy Should Be Rejected
    ...    ${TLS_INVALID_VERSION}
    ...    unsupported value VersionTLSInvalid for tls.MinVersion


*** Keywords ***
Setup
    [Documentation]    Test suite setup
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig    # for readiness checks
    ${config}=    Show Config    effective
    VAR    ${TLS_BASELINE}=    ${config}[apiServer][tls]    scope=SUITE

Teardown
    [Documentation]    Test suite teardown
    Logout MicroShift Host
    Remove Kubeconfig

Begin TLS Reload Test
    [Documentation]    Record the running process and choose the drop-in this test owns.
    ${pid}=    MicroShift Process ID
    Should Not Be Empty    ${pid}
    VAR    ${TLS_RELOAD_PID}=    ${pid}    scope=TEST
    ${suffix}=    Generate Random String    8    [LOWER][NUMBERS]
    VAR    ${TLS_RELOAD_DROP_IN}=    99-tls-reload-${suffix}    scope=TEST

Apply TLS Policy
    [Documentation]    Apply a policy that differs from the baseline and confirm it was applied live.
    [Arguments]    ${config}    ${min_version}    @{cipher_suites}
    VAR    &{policy}=    minVersion=${min_version}    cipherSuites=${cipher_suites}
    ${fields}=    TLS Changed Fields    ${TLS_BASELINE}    ${policy}
    IF    not $fields    RETURN
    ${event}    ${_}=    Drop In MicroShift Config Hot Reload    ${config}    ${TLS_RELOAD_DROP_IN}    @{fields}
    TLS Reload Should Target All Services    ${event}

TLS Changed Fields
    [Documentation]    Return the TLS field names that should appear in the outcome event.
    [Arguments]    ${before}    ${after}
    VAR    @{fields}=
    IF    $before["cipherSuites"] != $after["cipherSuites"]
        Append To List    ${fields}    apiServer.tls.cipherSuites
    END
    IF    $before["minVersion"] != $after["minVersion"]
        Append To List    ${fields}    apiServer.tls.minVersion
    END
    RETURN    ${fields}

Invalid TLS Policy Should Be Rejected
    [Documentation]    Wait for the watcher to reject the edit, then verify the reason and the live TLS policy.
    [Arguments]    ${config}    ${reason}
    TRY
        ${event}    ${_}=    Drop In MicroShift Config Hot Reload
        ...    ${config}    ${TLS_RELOAD_DROP_IN}    outcome=Rejected    timeout=30s
        Should Contain    ${event}[note]    ${reason}
        TLS Baseline Should Still Be Active
    FINALLY
        Remove Drop In MicroShift Config    ${TLS_RELOAD_DROP_IN}
    END

TLS Reload Should Target All Services
    [Documentation]    Check the applied event lists every service targeted by a TLS change.
    [Arguments]    ${event}
    ${services}=    Evaluate    set($event["note"].partition("; services: ")[2].split(", "))
    ${expected}=    Evaluate    set($TLS_RELOAD_SERVICES)
    Should Be Equal    ${services}    ${expected}

MicroShift Should Still Be Ready
    [Documentation]    Confirm the original MicroShift process is still running and the API is ready.
    ${pid}=    MicroShift Process ID
    Should Be Equal    ${pid}    ${TLS_RELOAD_PID}
    MicroShift Is Ready

TLS Baseline Should Still Be Active
    [Documentation]    Verify that the original process is ready and serves the original minimum TLS version.
    MicroShift Should Still Be Ready
    Check TLS Endpoints    -tls1_3    Protocol version: TLSv1.3
    IF    $TLS_BASELINE["minVersion"] == "VersionTLS13"
        Check TLS Endpoints    -tls1_2    alert protocol version    expected_rc=1
    ELSE
        Check TLS Endpoints    -tls1_2    Protocol version: TLSv1.2
    END

Restore TLS Policy Live
    [Documentation]    Remove the test drop-in and verify the original TLS policy was restored live.
    IF    not $TLS_RELOAD_DROP_IN    RETURN
    ${event}    ${_}=    Remove MicroShift Config Drop In Live    ${TLS_RELOAD_DROP_IN}
    IF    $event is not None    TLS Reload Should Target All Services    ${event}
    TLS Baseline Should Still Be Active

Openssl Connect Command
    [Documentation]    Verify the negotiated cipher or the specific TLS alert reported by OpenSSL.
    [Arguments]    ${port}    ${args}    ${expected}    ${expected_rc}
    ${stderr}    ${rc}=    Execute Command
    ...    timeout 5s openssl s_client -brief -connect localhost:${port} ${args} </dev/null
    ...    sudo=True    return_stdout=False    return_stderr=True    return_rc=True
    Should Be Equal As Integers    ${rc}    ${expected_rc}    msg=${stderr}
    Should Contain    ${stderr}    ${expected}

Check TLS Endpoints
    [Documentation]    Verify the TLS policy on the API server, controllers, kubelet, scheduler, and etcd.
    [Arguments]    ${args}    ${expected}    ${expected_rc}=0
    FOR    ${port}    IN    6443    8445    10250    10257    10259
        Wait Until Keyword Succeeds    10s    1s
        ...    Openssl Connect Command    ${port}    ${args}    ${expected}    ${expected_rc}
    END

    # etcd requires mTLS.
    Wait Until Keyword Succeeds    10s    1s
    ...    Openssl Connect Command    2379
    ...    ${args} -cert ${APISERVER_ETCD_CLIENT_CERT}/client.crt -key ${APISERVER_ETCD_CLIENT_CERT}/client.key
    ...    ${expected}    ${expected_rc}
