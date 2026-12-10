*** Settings ***
Documentation       Verify configuration reload and pause/resume without restarting MicroShift.

Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource

Suite Setup         Run Keywords
...                     Check Required Env Variables
...                     AND    Login MicroShift Host
...                     AND    Setup Kubeconfig
Suite Teardown      Run Keywords
...                     Remove Kubeconfig
...                     AND    Logout MicroShift Host


*** Variables ***
${RELOAD_PAUSE_DROP_IN}     99-test-config-reload-pause
${RELOAD_LOG_DROP_IN}       99-test-config-reload-log-level
${RELOAD_MULTUS_DROP_IN}    99-test-config-reload-multus
${RELOAD_DNS_BASELINE}      ${EMPTY}
${RELOAD_DNS_APPLIED}       ${False}


*** Test Cases ***
Pending Config Is Applied Only After Live Reload Resumes
    [Documentation]    Change DNS hosts support while paused, then apply it in the same MicroShift process.
    [Teardown]    Restore Live Reload Test Configuration
    ${config}=    Show Config    effective
    Should Be True    ${config}[configReload][enabled]
    VAR    ${RELOAD_DNS_BASELINE}=    ${config}[dns][hosts][status]    scope=TEST
    ${target}=    Set Variable If    $RELOAD_DNS_BASELINE == "Enabled"    Disabled    Enabled
    ${pid}=    MicroShift Process ID
    Should Not Be Empty    ${pid}
    Wait Until Keyword Succeeds    30s    1s    DNS Hosts ConfigMap Status Should Be    ${RELOAD_DNS_BASELINE}

    Write Reload Test Configuration    false    ${target}
    # Give the watcher time to observe the paused edit before replacing it.
    Sleep    1s
    DNS Hosts ConfigMap Status Should Be    ${RELOAD_DNS_BASELINE}

    ${previous}=    Snapshot Config Reload Attempts
    Write Reload Test Configuration    true    ${target}
    Wait For In-Process Config Reload    ${pid}    ${previous}    dns.hosts.status
    VAR    ${RELOAD_DNS_APPLIED}=    ${True}    scope=TEST
    Wait Until Keyword Succeeds    30s    1s    DNS Hosts ConfigMap Status Should Be    ${target}

Log Level Is Applied Live And Allows A Later API Server Restart
    [Documentation]    Change the verbosity without restarting any service, then reload an API server setting.
    ${config}=    Show Config    effective
    ${level}=    Set Variable If    $config["debugging"]["logLevel"].lower() == "debug"    Trace    Debug
    ${max_files}=    Evaluate    $config["apiServer"]["auditLog"]["maxFiles"] + 1
    VAR    ${logging}=    debugging: {logLevel: ${level}}\n
    ${event}    ${_}=    Drop In MicroShift Config Hot Reload
    ...    ${logging}    ${RELOAD_LOG_DROP_IN}    debugging.logLevel
    Should End With    ${event}[note]    ; services: none

    VAR    ${yaml}=    ${logging}apiServer: {auditLog: {maxFiles: ${max_files}}}\n
    ${event}    ${_}=    Drop In MicroShift Config Hot Reload
    ...    ${yaml}    ${RELOAD_LOG_DROP_IN}    apiServer.auditLog.maxFiles
    Should End With    ${event}[note]    ; services: kube-apiserver
    [Teardown]    Restore Log Level Reload Test Configuration

Multus Enable Requires A Prepared Host
    [Documentation]    Reject live enablement before restarting infrastructure when the Multus RPM is missing.
    ${config}=    Show Config    effective
    Skip If    $config["network"]["multus"]["status"] == "Enabled"    Multus is already enabled.
    ${_}    ${rc}=    Execute Command
    ...    test -f /etc/crio/crio.conf.d/12-microshift-multus.conf
    ...    sudo=True
    ...    return_rc=True
    Skip If    $rc == 0    This case requires a host without the Multus CRI-O configuration.
    Should Be Equal As Integers    ${rc}    1
    VAR    ${yaml}=    network: {multus: {status: Enabled}}\n
    ${event}    ${_}=    Drop In MicroShift Config Hot Reload
    ...    ${yaml}    ${RELOAD_MULTUS_DROP_IN}    network.multus.status    outcome=Rejected
    Should Contain    ${event}[note]    requires the Multus RPM
    [Teardown]    Remove Drop In MicroShift Config    ${RELOAD_MULTUS_DROP_IN}


*** Keywords ***
Write Reload Test Configuration
    [Documentation]    Atomically set the live reload switch and DNS hosts status in one drop-in.
    [Arguments]    ${enabled}    ${status}
    ${yaml}=    Set Variable    configReload: {enabled: ${enabled}}\ndns: {hosts: {status: ${status}}}\n
    Drop In MicroShift Config    ${yaml}    ${RELOAD_PAUSE_DROP_IN}

DNS Hosts ConfigMap Status Should Be
    [Documentation]    Check whether the managed CoreDNS hosts ConfigMap exists.
    [Arguments]    ${status}
    ${configmap}=    Run With Kubeconfig    oc get configmap hosts-file -n openshift-dns --ignore-not-found -o name
    IF    $status == "Enabled"
        Should Not Be Empty    ${configmap}
    ELSE
        Should Be Empty    ${configmap}
    END

Restore Live Reload Test Configuration
    [Documentation]    Remove the test override and wait for the original DNS hosts state.
    IF    $RELOAD_DNS_APPLIED
        Remove MicroShift Config Drop In Live    ${RELOAD_PAUSE_DROP_IN}    dns.hosts.status
    ELSE
        Remove Drop In MicroShift Config    ${RELOAD_PAUSE_DROP_IN}
    END
    IF    $RELOAD_DNS_BASELINE
        Wait Until Keyword Succeeds    30s    1s    DNS Hosts ConfigMap Status Should Be    ${RELOAD_DNS_BASELINE}
    END

Restore Log Level Reload Test Configuration
    [Documentation]    Remove the test override and wait for reversion if both edits succeeded.
    IF    $TEST_STATUS == "PASS"
        Remove MicroShift Config Drop In Live
        ...    ${RELOAD_LOG_DROP_IN}
        ...    debugging.logLevel
        ...    apiServer.auditLog.maxFiles
    ELSE
        Remove Drop In MicroShift Config    ${RELOAD_LOG_DROP_IN}
    END
