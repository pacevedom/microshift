*** Settings ***
Documentation       Verify that configuration edits can be paused and resumed without restarting MicroShift.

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
