*** Settings ***
Documentation       Core DNS smoke tests

Library             Collections
Resource            ../../resources/common.resource
Resource            ../../resources/oc.resource
Resource            ../../resources/microshift-network.resource
Resource            ../../resources/dns.resource
Resource            ../../resources/microshift-config.resource
Resource            ../../resources/microshift-process.resource
Resource            ../../resources/hosts.resource

Suite Setup         Run Keywords
...                     Setup Suite With Namespace
...                     AND    Load DNS Hosts Baseline
Suite Teardown      Teardown Suite With Namespace

Test Tags           slow


*** Variables ***
${FAKE_LISTEN_IP}       99.99.99.99
${CUSTOM_HOSTS_FILE}    /tmp/hosts23
${PODS_HOSTS_FILE}      /tmp/hosts/hosts
${HOSTNAME}             ${EMPTY}
${UPDATED_HOSTNAME}     ${EMPTY}
${DNS_TEST_IP_ADDED}    ${False}
${SYNC_FREQUENCY}       ${EMPTY}


*** Test Cases ***
Resolve Host from Default Hosts File
    [Documentation]    Resolve host from default hosts file
    [Setup]    Setup With Hosts File    /etc/hosts
    Resolve Host From Pod    ${HOSTNAME}
    [Teardown]    Teardown Hosts File    /etc/hosts

Resolve Host from Non-Default Hosts File
    [Documentation]    Resolve host from default hosts file
    [Setup]    Setup With Hosts File    ${CUSTOM_HOSTS_FILE}    ${SYNC_FREQUENCY}
    Resolve Host From Pod    ${HOSTNAME}
    [Teardown]    Teardown Hosts File    ${CUSTOM_HOSTS_FILE}

Dynamic Hosts File Update Without Restart
    [Documentation]    Verify hosts file changes are reflected without MicroShift or pod restarts
    [Setup]    Setup With Hosts File    ${CUSTOM_HOSTS_FILE}    ${SYNC_FREQUENCY}
    Resolve Host From Pod    ${HOSTNAME}
    ${UPDATED_HOSTNAME}=    Generate Random HostName
    Add Entry To Hosts    ${FAKE_LISTEN_IP}    ${UPDATED_HOSTNAME}    ${CUSTOM_HOSTS_FILE}
    Resolve Host From Pod    ${UPDATED_HOSTNAME}
    [Teardown]    Teardown Hosts File    ${CUSTOM_HOSTS_FILE}

Disable CoreDNS Hosts And Verify ConfigMap Removed
    [Documentation]    Disable CoreDNS hosts without restarting MicroShift and verify the ConfigMap is removed.
    [Setup]    Set DNS Hosts Status    Enabled
    Oc Get    configmap    openshift-dns    hosts-file
    Set DNS Hosts Status    Disabled
    ${configmap}=    Run With Kubeconfig    oc get configmap hosts-file -n openshift-dns --ignore-not-found -o name
    Should Be Empty    ${configmap}
    [Teardown]    Restore DNS Hosts Config


*** Keywords ***
Apply DNS Test Drop In
    [Documentation]    Write a changed drop-in and wait for the expected fields to be applied.
    [Arguments]    ${kind}    ${content}    @{fields}
    Drop In MicroShift Config Hot Reload    ${content}    99-${NAMESPACE}-dns-${kind}    @{fields}

Restore DNS Test Drop In
    [Documentation]    Remove an override written by this suite and wait for the live reversion.
    [Arguments]    ${kind}
    Remove MicroShift Config Drop In Live    99-${NAMESPACE}-dns-${kind}

Set DNS Hosts Status
    [Documentation]    Toggle hosts support without changing the configured file.
    [Arguments]    ${status}
    IF    $status == $DNS_BASELINE_HOSTS["status"]
        Restore DNS Test Drop In    status
        RETURN
    END
    ${config}=    Catenate    SEPARATOR=\n
    ...    dns:
    ...    \ \ hosts:
    ...    \ \ \ status: ${status}
    Apply DNS Test Drop In    status    ${config}    dns.hosts.status

Set DNS Hosts File
    [Documentation]    Switch the hosts file while hosts support is enabled, optionally speeding up volume sync.
    [Arguments]    ${hostsfile}    ${frequency}
    VAR    @{fields}=
    IF    $hostsfile != $DNS_BASELINE_HOSTS["file"]
        Append To List    ${fields}    dns.hosts.file
    END
    IF    $frequency and $frequency != $DNS_BASELINE_FREQUENCY
        Append To List    ${fields}    kubelet
    END
    IF    not $fields    RETURN
    ${config}=    Catenate    SEPARATOR=\n
    ...    dns:
    ...    \ \ hosts:
    ...    \ \ \ file: ${hostsfile}
    IF    "kubelet" in $fields
        ${config}=    Catenate    SEPARATOR=\n
        ...    ${config}
        ...    kubelet:
        ...    \ \ syncFrequency: ${frequency}
    END
    Apply DNS Test Drop In    file    ${config}    @{fields}

Setup With Hosts File
    [Documentation]    Live-reload the hosts config and wait for a CoreDNS pod with the hosts volume to be ready.
    [Arguments]    ${hostsfile}    ${frequency}=${EMPTY}
    Add Fake IP To NIC    ${FAKE_LISTEN_IP}
    VAR    ${DNS_TEST_IP_ADDED}=    ${True}    scope=TEST
    ${hostname}=    Generate Random HostName
    VAR    ${HOSTNAME}=    ${hostname}    scope=TEST
    Add Entry To Hosts    ${FAKE_LISTEN_IP}    ${HOSTNAME}    ${hostsfile}
    Set DNS Hosts Status    Enabled
    Set DNS Hosts File    ${hostsfile}    ${frequency}
    Wait Until Keyword Succeeds    90s    1s    CoreDNS Pod With Hosts Volume Should Be Ready

CoreDNS Pod With Hosts Volume Should Be Ready
    [Documentation]    Do not count the old serving pod during a surge rollout if it lacks the hosts volume.
    ${output}=    Run With Kubeconfig
    ...    oc get pods -n openshift-dns -l dns.operator.openshift.io/daemonset-dns=default -o yaml
    ...    timeout=5s
    ${list}=    Yaml Parse    ${output}
    FOR    ${pod}    IN    @{list}[items]
        IF    $pod["metadata"].get("deletionTimestamp")    CONTINUE
        ${hosts}=    Evaluate
        ...    any(v.get("configMap", {}).get("name") == "hosts-file" for v in $pod["spec"].get("volumes", []))
        ${ready}=    Evaluate
        ...    any(c["type"] == "Ready" and c["status"] == "True" for c in $pod.get("status", {}).get("conditions", []))
        IF    $hosts and $ready    RETURN
    END
    Fail    No ready CoreDNS pod has the hosts-file ConfigMap volume

Restore DNS Hosts Config
    [Documentation]    Restore the original file before restoring the original hosts status.
    TRY
        Restore DNS Test Drop In    file
    FINALLY
        Restore DNS Test Drop In    status
    END

Teardown Hosts File
    [Documentation]    Restore DNS config and remove entries from the file they were added to.
    [Arguments]    ${hostsfile}
    Run Keywords
    ...    Restore DNS Hosts Config
    ...    AND    Remove DNS Test Host Entries    ${hostsfile}
    ...    AND    Run Keyword If    ${DNS_TEST_IP_ADDED}    Remove Fake IP From NIC    ${FAKE_LISTEN_IP}

Remove DNS Test Host Entries
    [Documentation]    Remove only entries generated by this test, even if its first lookup failed.
    [Arguments]    ${hostsfile}
    FOR    ${name}    IN    ${HOSTNAME}    ${UPDATED_HOSTNAME}
        IF    $name    Remove Entry From Hosts    ${name}    ${hostsfile}
    END

Load DNS Hosts Baseline
    [Documentation]    Read the initial settings once so no-op edits do not wait for events.
    ${config}=    Show Config    effective
    TRY
        VAR    ${DNS_BASELINE_HOSTS}=    ${config}[dns][hosts]    scope=SUITE
    EXCEPT
        Skip    CoreDNS hosts feature not available in this MicroShift version
    END
    ${frequency}=    Evaluate    ($config.get("kubelet") or {}).get("syncFrequency")
    VAR    ${DNS_BASELINE_FREQUENCY}=    ${frequency}    scope=SUITE
