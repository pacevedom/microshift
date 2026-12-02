*** Settings ***
Documentation       Tests live reload of API server serving credentials.

Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource

Suite Setup         Set Up API Credential Reload Test
Suite Teardown      Clean Up API Credential Reload Test

Test Tags           certificates    slow


*** Variables ***
${API_RELOAD_SAN}           99-test-api-credentials-san
${API_RELOAD_APPLIED}       ${False}
${ADMIN_DIR}                /var/lib/microshift/resources/kubeadmin
${EXTERNAL_CA}              /var/lib/microshift/certs/kube-apiserver-external-signer/ca.crt


*** Test Cases ***
External API SAN Can Be Added And Removed Live
    [Documentation]    Reissue the serving leaf and update per-host kubeconfigs without restarting MicroShift.
    ${pid}=    MicroShift Process ID
    Should Not Be Empty    ${pid}
    ${internal}=    Internal Admin Kubeconfig Checksum
    ${suffix}=    Generate Random String    8    [LOWER][NUMBERS]
    ${hostname}=    Set Variable    api-${suffix}.example.test
    ${config}=    Show Config    effective
    ${names}=    Evaluate    json.dumps(($config['apiServer']['subjectAltNames'] or []) + [$hostname])    modules=json
    ${override}=    Set Variable    apiServer:\n\ \ subjectAltNames: ${names}\n

    ${event}    ${_}=    Drop In MicroShift Config Hot Reload    ${override}    ${API_RELOAD_SAN}    apiServer.subjectAltNames
    VAR    ${API_RELOAD_APPLIED}=    ${True}    scope=SUITE
    API SAN Reload Should Target Only API Services    ${event}
    ${stdout}    ${rc}=    Execute Command
    ...    openssl s_client -connect 127.0.0.1:6443 -servername ${hostname} -verify_hostname ${hostname} -verify_return_error -CAfile ${EXTERNAL_CA} </dev/null 2>&1
    ...    sudo=True    return_rc=True
    Should Be Equal As Integers    ${rc}    0    msg=${stdout}
    ${server}=    Execute Command    grep '^[[:space:]]*server:' ${ADMIN_DIR}/${hostname}/kubeconfig    sudo=True
    Should Contain    ${server}    server: https://${hostname}:6443
    ${current}=    Internal Admin Kubeconfig Checksum
    Should Be Equal    ${internal}    ${current}

    ${event}    ${_}=    Remove MicroShift Config Drop In Live    ${API_RELOAD_SAN}    apiServer.subjectAltNames
    VAR    ${API_RELOAD_APPLIED}=    ${False}    scope=SUITE
    API SAN Reload Should Target Only API Services    ${event}
    Verify Remote File Does Not Exist With Sudo    ${ADMIN_DIR}/${hostname}/kubeconfig
    ${stdout}=    Execute Command
    ...    openssl s_client -connect 127.0.0.1:6443 -servername ${hostname} </dev/null 2>/dev/null | openssl x509 -noout -checkhost ${hostname}
    Should Contain    ${stdout}    does NOT match certificate
    ${current_pid}=    MicroShift Process ID
    Should Be Equal    ${pid}    ${current_pid}

Reserved API SAN Fails Before Restart
    [Documentation]    A failed credential preparation reports the cause and leaves the admin kubeconfig intact.
    [Teardown]    Remove Drop In MicroShift Config    ${API_RELOAD_SAN}
    ${internal}=    Internal Admin Kubeconfig Checksum
    ${config}=    Show Config    effective
    ${names}=    Evaluate    json.dumps(($config['apiServer']['subjectAltNames'] or []) + ['kubeconfig'])    modules=json
    ${override}=    Set Variable    apiServer:\n\ \ subjectAltNames: ${names}\n
    ${event}    ${_}=    Drop In MicroShift Config Hot Reload
    ...    ${override}    ${API_RELOAD_SAN}    apiServer.subjectAltNames    outcome=Failed
    Should Contain    ${event}[note]    stage: prepare; failed service: api-server-credentials; recovery: unchanged
    Should Contain
    ...    ${event}[note]
    ...    error: invalid name for generated administrator kubeconfig: "kubeconfig" is reserved
    ${current}=    Internal Admin Kubeconfig Checksum
    Should Be Equal    ${internal}    ${current}


Configured External API SAN Is Served After Restart
    [Documentation]    The managed API certificate serves a configured name even if the client cannot resolve it.
    [Tags]    restart
    ${config}=    Show Config    effective
    VAR    ${hostname}=    startup-api.example.test
    ${names}=    Evaluate    json.dumps(($config['apiServer']['subjectAltNames'] or []) + [$hostname])    modules=json
    Drop In MicroShift Config    apiServer:\n\ \ subjectAltNames: ${names}\n    ${API_RELOAD_SAN}
    Restart MicroShift
    Command Should Work
    ...    openssl s_client -connect 127.0.0.1:6443 -servername ${hostname} -verify_hostname ${hostname} -verify_return_error -CAfile ${EXTERNAL_CA} </dev/null

    [Teardown]    Run Keywords
    ...    Remove Drop In MicroShift Config    ${API_RELOAD_SAN}
    ...    AND    Restart MicroShift


*** Keywords ***
Set Up API Credential Reload Test
    [Documentation]    Connect to the default test node and configure cluster credentials.
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig

Clean Up API Credential Reload Test
    [Documentation]    Restore the original SANs if the test left an override on disk.
    TRY
        ${_}    ${rc}=    Execute Command    test -f /etc/microshift/config.d/${API_RELOAD_SAN}.yaml
        ...    sudo=True    return_rc=True
        IF    ${rc} != 0    RETURN
        IF    $API_RELOAD_APPLIED
            ${event}    ${_}=    Remove MicroShift Config Drop In Live    ${API_RELOAD_SAN}    apiServer.subjectAltNames
            API SAN Reload Should Target Only API Services    ${event}
        ELSE
            Remove Drop In MicroShift Config    ${API_RELOAD_SAN}
        END
    FINALLY
        Remove Kubeconfig
        Logout MicroShift Host
    END

API SAN Reload Should Target Only API Services
    [Documentation]    Verify the applied change only targeted the API server and its serving credentials.
    [Arguments]    ${event}
    Should End With    ${event}[note]    services: api-server-credentials, kube-apiserver

Internal Admin Kubeconfig Checksum
    [Documentation]    Get a digest without logging the embedded admin key.
    ${sum}    ${rc}=    Execute Command    sha256sum ${ADMIN_DIR}/kubeconfig    sudo=True    return_rc=True
    Should Be Equal As Integers    ${rc}    0
    RETURN    ${sum}
