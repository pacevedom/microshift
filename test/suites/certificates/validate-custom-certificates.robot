*** Settings ***
Documentation       Tests custom certificates functionality

Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource
Resource            ../../resources/openssl.resource
Resource            ../../resources/hosts.resource
Library             ../../resources/journalctl.py

Suite Setup         Setup
Suite Teardown      Teardown
Test Setup          Setup Test
Test Teardown       Teardown Test

Test Tags           slow


*** Variables ***
${CSR_CONFIG}                    ./assets/custom-certs/csr.conf.template
${MASTER_IP}                     1.1.1.1
${NAMED_CERTIFICATES_DROP_IN}    ${None}
${NAMED_CERTIFICATES_ACTIVE}     ${False}
${ADMIN_KUBECONFIG}              ${None}
${CUSTOM_HOSTNAME}               ${None}


*** Test Cases ***
Test Missing File
    [Documentation]    Startup ignores missing certificate files with a warning, unlike live validation.
    [Tags]    restart
    ${cursor}=    Get Journal Cursor
    Configure Named Certificates    startup=${True}
    Pattern Should Appear In Log Output    ${cursor}    unparsable certificates are ignored
    MicroShift Is Live

Test Expired Cert
    [Documentation]    Startup serves an expired certificate that TLS clients refuse; live validation rejects it.
    [Tags]    restart
    Create Keys
    ${hostname}=    Generate Random HostName
    Create Cert    TestCN    ${hostname}    5.5.5.5    0
    Upload Certificates
    Configure Named Certificates    startup=${True}
    Use Named Certificate Kubeconfig    ${hostname}
    OC Should Fail To Connect With Expired Cert

Test Local Cert
    [Documentation]    Startup ignores reserved localhost certificates with a warning, unlike live validation.
    [Tags]    restart
    ${cursor}=    Get Journal Cursor
    Create Keys
    Create Cert    TestCN    localhost
    Upload Certificates
    Configure Named Certificates    startup=${True}
    Pattern Should Appear In Log Output    ${cursor}    is not allowed - ignoring
    MicroShift Is Live

Test SAN Cert
    [Documentation]    Serve a new SNI certificate after a live reload.
    Create Keys
    ${hostname}=    Generate Random HostName
    Create Cert    TestCN    ${hostname}
    Upload Certificates
    Configure Named Certificates    test
    Use Named Certificate Kubeconfig    ${hostname}
    OC Should Fail To Connect With Unknown CA
    MicroShift Is Live With Custom CA    ${TMPDIR}/ca.crt

Test Wildcard Only Cert
    [Documentation]    Serve a wildcard certificate after a live reload.
    Create Keys
    ${hostname}=    Generate Random HostName
    Create Cert    TestCN    *.api.com
    Upload Certificates
    Configure Named Certificates
    Use Named Certificate Kubeconfig    ${hostname}    TestCN
    Replace Server In Kubeconfig    ${hostname}
    OC Should Fail To Connect With Unknown CA
    MicroShift Is Live With Custom CA    ${TMPDIR}/ca.crt

Test Wildcard With Names Cert
    [Documentation]    Serve a wildcard certificate with an explicit SNI name after a live reload.
    Create Keys
    ${hostname}=    Generate Random HostName
    Create Cert    TestCN    *.api.com
    Upload Certificates
    Configure Named Certificates    ${hostname}
    Use Named Certificate Kubeconfig    ${hostname}
    OC Should Fail To Connect With Unknown CA
    MicroShift Is Live With Custom CA    ${TMPDIR}/ca.crt


*** Keywords ***
Setup
    [Documentation]    Set up all of the tests in this suite
    Check Required Env Variables
    Login MicroShift Host
    Setup Kubeconfig
    ${config}=    Show Config    effective
    ${named}=    Evaluate    $config['apiServer'].get('namedCertificates') or []
    VAR    ${ORIGINAL_NAMED_CERTIFICATES}=    ${named}    scope=SUITE

Setup Test
    [Documentation]    Create a private certificate directory for the test.
    ${tmp}=    Create Random Temp Directory
    VAR    ${TMPDIR}=    ${tmp}    scope=TEST

Teardown Test
    [Documentation]    Restore the admin kubeconfig before polling for the test drop-in removal.
    TRY
        Reset Named Certificate Kubeconfig
    FINALLY
        TRY
            IF    $NAMED_CERTIFICATES_ACTIVE
                Remove MicroShift Config Drop In Live    ${NAMED_CERTIFICATES_DROP_IN}    apiServer.namedCertificates
                MicroShift Is Ready
            ELSE IF    $NAMED_CERTIFICATES_DROP_IN is not None
                Remove Drop In MicroShift Config    ${NAMED_CERTIFICATES_DROP_IN}
            END
        FINALLY
            IF    $CUSTOM_HOSTNAME is not None
                Remove Entry From Local Hosts    ${CUSTOM_HOSTNAME}
            END
        END
    END

Teardown
    [Documentation]    Test suite teardown
    Remove Kubeconfig
    Logout MicroShift Host

Create Keys
    [Documentation]    Create a certificate CA
    Openssl    genrsa -out ${TMPDIR}/ca.key 2048
    Openssl    genrsa -out ${TMPDIR}/server.key 2048
    Openssl    req -x509 -new -nodes -key ${TMPDIR}/ca.key -subj "/CN\=${MASTER_IP}"
    ...    -days 10000 -out ${TMPDIR}/ca.crt

Create Cert
    [Documentation]    Create a certificate
    [Arguments]    ${cert_cn}    ${cert_san_dns}=${EMPTY}    ${cert_san_ip}=${EMPTY}    ${expiry_days}=1000
    VAR    ${CERT_CN}=    ${cert_cn}    scope=GLOBAL
    IF    "${cert_san_dns}"!="${EMPTY}"
        VAR    ${CERT_SAN_DNS}=    DNS.1 = ${cert_san_dns}    scope=GLOBAL
    ELSE
        VAR    ${CERT_SAN_DNS}=    ${EMPTY}    scope=GLOBAL
    END

    IF    "${cert_san_ip}"!="${EMPTY}"
        VAR    ${CERT_SAN_IP}=    IP.1 = ${cert_san_ip}    scope=GLOBAL
    ELSE
        VAR    ${CERT_SAN_IP}=    ${EMPTY}    scope=GLOBAL
    END
    Generate CSR Config    ${CSR_CONFIG}    ${TMPDIR}/csr.conf
    Openssl    req -new -key ${TMPDIR}/server.key -out ${TMPDIR}/server.csr -config ${TMPDIR}/csr.conf
    Openssl    x509 -req -in ${TMPDIR}/server.csr -CA ${TMPDIR}/ca.crt -CAkey ${TMPDIR}/ca.key -CAcreateserial
    ...    -out ${TMPDIR}/server.crt -days ${expiry_days} -extensions v3_ext -extfile ${TMPDIR}/csr.conf -sha256

Upload Certificates
    [Documentation]    Upload certificates to remote host
    Put Directory    ${TMPDIR}    ${TMPDIR}

Configure Named Certificates
    [Documentation]    Add a test certificate without changing the existing SANs or other named certificates.
    [Arguments]    ${sni}=${EMPTY}    ${startup}=${False}
    ${names}=    Create List
    IF    $sni
        ${names}=    Create List    ${sni}
    END
    ${entry}=    Create Dictionary    certPath=${TMPDIR}/server.crt    keyPath=${TMPDIR}/server.key    names=${names}
    ${named}=    Evaluate    json.dumps($ORIGINAL_NAMED_CERTIFICATES + [$entry])    modules=json
    ${config}=    Set Variable    apiServer:\n\ \ namedCertificates: ${named}\n
    ${suffix}=    Generate Random String    8    [LOWER][NUMBERS]
    VAR    ${NAMED_CERTIFICATES_DROP_IN}=    99-test-named-cert-${suffix}    scope=TEST
    IF    $startup
        Drop In MicroShift Config    ${config}    ${NAMED_CERTIFICATES_DROP_IN}
        Restart MicroShift
    ELSE
        Drop In MicroShift Config Hot Reload    ${config}    ${NAMED_CERTIFICATES_DROP_IN}    apiServer.namedCertificates
    END
    VAR    ${NAMED_CERTIFICATES_ACTIVE}=    ${True}    scope=TEST
    IF    not $startup
        MicroShift Is Ready
    END

Use Named Certificate Kubeconfig
    [Documentation]    Use the generated kubeconfig for TLS checks without losing the original admin credentials.
    [Arguments]    ${hostname}    ${kubeconfig_host}=${hostname}
    VAR    ${CUSTOM_HOSTNAME}=    ${hostname}    scope=TEST
    Add Entry To Local Hosts    ${USHIFT_HOST}    ${hostname}
    VAR    ${ADMIN_KUBECONFIG}=    ${KUBECONFIG}    scope=TEST
    Setup Custom Kubeconfig    ${kubeconfig_host}

Reset Named Certificate Kubeconfig
    [Documentation]    Reset the kubeconfig used by event polling and remove the temporary custom kubeconfig.
    IF    $ADMIN_KUBECONFIG is None    RETURN
    ${custom}=    Set Variable    ${KUBECONFIG}
    VAR    ${KUBECONFIG}=    ${ADMIN_KUBECONFIG}    scope=SUITE
    IF    $custom != $ADMIN_KUBECONFIG
        Remove File    ${custom}
    END

Replace Server In Kubeconfig
    [Documentation]    replace the server part of kubeconfig
    [Arguments]    ${fqdn}
    ${result}=    Run Process    sudo sed -i "s|server:.*|server: https:\/\/${fqdn}:6443|" ${KUBECONFIG}    shell=True
    Should Be Equal As Integers    ${result.rc}    0

OC Should Fail To Connect With Unknown CA
    [Documentation]    Check the /livez endpoint
    ${stdout}=    Run With Kubeconfig    oc get --raw='/livez'    allow_fail=True
    Should Contain    ${stdout}    certificate signed by unknown authority    strip_spaces=True

OC Should Fail To Connect With Expired Cert
    [Documentation]    Check the /livez endpoint
    ${stdout}=    Run With Kubeconfig    oc get --raw='/livez'    allow_fail=True
    Should Contain    ${stdout}    certificate has expired or is not yet valid    strip_spaces=True

MicroShift Is Live With Custom CA
    [Documentation]    Check the /livez endpoint with Custom CA
    [Arguments]    ${ca_path}
    MicroShift Is Live    --certificate-authority ${ca_path}
