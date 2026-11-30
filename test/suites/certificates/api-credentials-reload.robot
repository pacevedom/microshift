*** Settings ***
Documentation       Tests live reload of API server serving credentials.

Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource

Suite Setup         Set Up API Credential Reload Test
Suite Teardown      Clean Up API Credential Reload Test

Test Tags           certificates    slow


*** Variables ***
${API_RELOAD_SAN}           99-test-api-credentials-san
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

    ${previous}=    Get Config Reload Events
    Drop In MicroShift Config    ${override}    ${API_RELOAD_SAN}
    Wait Until Keyword Succeeds    90s    1s    API SAN Reload Should Be Applied    ${previous}
    ${stdout}    ${rc}=    Execute Command
    ...    openssl s_client -connect 127.0.0.1:6443 -servername ${hostname} -verify_hostname ${hostname} -verify_return_error -CAfile ${EXTERNAL_CA} </dev/null 2>&1
    ...    sudo=True    return_rc=True
    Should Be Equal As Integers    ${rc}    0    msg=${stdout}
    ${server}=    Execute Command    grep '^[[:space:]]*server:' ${ADMIN_DIR}/${hostname}/kubeconfig    sudo=True
    Should Contain    ${server}    server: https://${hostname}:6443
    ${current}=    Internal Admin Kubeconfig Checksum
    Should Be Equal    ${internal}    ${current}

    ${previous}=    Get Config Reload Events
    Remove Drop In MicroShift Config    ${API_RELOAD_SAN}
    Wait Until Keyword Succeeds    90s    1s    API SAN Reload Should Be Applied    ${previous}
    Verify Remote File Does Not Exist With Sudo    ${ADMIN_DIR}/${hostname}/kubeconfig
    ${stdout}=    Execute Command
    ...    openssl s_client -connect 127.0.0.1:6443 -servername ${hostname} </dev/null 2>/dev/null | openssl x509 -noout -checkhost ${hostname}
    Should Contain    ${stdout}    does NOT match certificate
    ${current_pid}=    MicroShift Process ID
    Should Be Equal    ${pid}    ${current_pid}


*** Keywords ***
Set Up API Credential Reload Test
    [Documentation]    Connect to the default test node and configure cluster credentials.
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig

Clean Up API Credential Reload Test
    [Documentation]    Restore the original SANs if the test left an override on disk.
    ${_}    ${exists}=    Execute Command    test -f /etc/microshift/config.d/${API_RELOAD_SAN}.yaml    return_rc=True
    TRY
        IF    ${exists} == 0
            ${previous}=    Get Config Reload Events
            Remove Drop In MicroShift Config    ${API_RELOAD_SAN}
            Wait Until Keyword Succeeds    90s    1s    API SAN Reload Should Be Applied    ${previous}
        END
    FINALLY
        Remove Kubeconfig
        Logout MicroShift Host
    END

API SAN Reload Should Be Applied
    [Documentation]    Require a new applied SAN reload targeting only the API server and its credentials.
    [Arguments]    ${previous}
    ${events}=    Get Config Reload Events
    FOR    ${name}    ${event}    IN    &{events}
        IF    $event["reason"] != "ConfigReloadApplied"    CONTINUE
        ${detected}=    Evaluate    $name.removesuffix(".applied") + ".detected"
        IF    $name in $previous or $detected in $previous    CONTINUE
        IF    "; fields: apiServer.subjectAltNames; " not in $event["note"]    CONTINUE
        Should End With    ${event}[note]    services: api-server-credentials, kube-apiserver
        RETURN
    END
    Fail    No new applied API SAN reload

Internal Admin Kubeconfig Checksum
    [Documentation]    Get a digest without logging the embedded admin key.
    ${sum}    ${rc}=    Execute Command    sha256sum ${ADMIN_DIR}/kubeconfig    sudo=True    return_rc=True
    Should Be Equal As Integers    ${rc}    0
    RETURN    ${sum}
