*** Settings ***
Documentation       Keywords for running the microshift command line.

Library             OperatingSystem
Library             Process
Library             String
Library             SSHLibrary
Library             DataFormats.py
Resource            common.resource
Resource            microshift-process.resource


*** Variables ***
${LVMD_VG_OVERRIDE}     ${EMPTY}


*** Keywords ***
Save Default MicroShift Config
    [Documentation]    Fetch the current config settings and preserve them as the default
    ...
    ...    Sets the suite variable DEFAULT_MICROSHIFT_CONFIG to the text value
    ...    based on the contents of /etc/microshift/config.yaml, if it exists, or
    ...    an empty string if the file does not exist.
    ...
    ...    This keyword is meant to be used from a Setup step.
    ${stdout}    ${rc}=    Execute Command
    ...    cat /etc/microshift/config.yaml
    ...    sudo=True    return_rc=True
    IF    ${rc} == 0
        VAR    ${DEFAULT_MICROSHIFT_CONFIG}=    ${stdout}    scope=SUITE
    ELSE
        VAR    ${DEFAULT_MICROSHIFT_CONFIG}=    ${EMPTY}    scope=SUITE
    END

Restore Default MicroShift Config
    [Documentation]    Replace the microshift config file with the original defaults.
    ...
    ...    If there was no configuration file originally, delete any file that is there now.
    ${len}=    Get Length    ${DEFAULT_MICROSHIFT_CONFIG}
    IF    ${len} == 0
        # If there was no configuration file to start with, we do not want to create
        # a new one, even if it is empty.
        Clear MicroShift Config
    ELSE
        Upload MicroShift Config    ${DEFAULT_MICROSHIFT_CONFIG}
    END

Extend MicroShift Config
    [Documentation]    Return combination of default config and input argument as a string.
    ...
    ...    The values are parsed as YAML and merged additively (no keys are deleted
    ...    and list values are extended but not replaced) by 'Yaml Merge'.
    [Arguments]    ${config}
    ${merged}=    Yaml Merge    ${DEFAULT_MICROSHIFT_CONFIG}    ${config}
    RETURN    ${merged}

Replace MicroShift Config
    [Documentation]    Return a replacement of the input argument in the default config
    ...    as a string.
    [Arguments]    ${config}
    ${replaced}=    Yaml Replace    ${DEFAULT_MICROSHIFT_CONFIG}    ${config}
    RETURN    ${replaced}

Clear MicroShift Config
    [Documentation]    Remove any configuration file
    ${stdout}    ${rc}=    Execute Command
    ...    rm -f /etc/microshift/config.yaml
    ...    sudo=True    return_rc=True

Upload MicroShift Config
    [Documentation]    Upload a new configuration file to the MicroShift host
    [Arguments]    ${config_content}
    Upload String To File    ${config_content}    /etc/microshift/config.yaml

Drop In MicroShift Config
    [Documentation]    Upload a drop-in configuration file to the MicroShift host
    [Arguments]    ${config_content}    ${name}
    Upload String To File    ${config_content}    /etc/microshift/config.d/${name}.yaml

Remove Drop In MicroShift Config
    [Documentation]    Remove a drop-in configuration file from MicroShift host
    [Arguments]    ${name}
    ${stdout}    ${rc}=    Execute Command
    ...    rm -f /etc/microshift/config.d/${name}.yaml
    ...    sudo=True    return_rc=True
    Should Be Equal As Integers    ${rc}    0    msg=Could not remove the ${name} config drop-in

Drop In MicroShift Config Hot Reload
    [Documentation]    Write a drop-in that changes effective config, then check its reload outcome and the MicroShift PID.
    ...    Do not use for a no-op: the watcher emits no event when effective config does not change.
    [Arguments]    ${config_content}    ${name}    @{fields}    ${outcome}=Applied    ${timeout}=90s
    ${pid}=    MicroShift Process ID
    Should Not Be Empty    ${pid}
    ${previous}=    Snapshot Config Reload Attempts
    Drop In MicroShift Config    ${config_content}    ${name}
    ${event}    ${events}=    Wait For In-Process Config Reload
    ...    ${pid}    ${previous}    @{fields}    outcome=${outcome}    timeout=${timeout}
    RETURN    ${event}    ${events}

Remove MicroShift Config Drop In Live
    [Documentation]    Remove an applied drop-in that changes effective config and wait for the live reversion.
    ...    If the test did not create the file or already removed it, return without waiting.
    ...    Use plain removal for rejected edits or no-ops, which do not generate an Applied event on removal.
    [Arguments]    ${name}    @{fields}    ${timeout}=90s
    ${_}    ${rc}=    Execute Command    test -f /etc/microshift/config.d/${name}.yaml
    ...    sudo=True    return_rc=True
    IF    ${rc} == 1    RETURN    ${None}    ${None}
    Should Be Equal As Integers    ${rc}    0    msg=Could not check the ${name} config drop-in
    TRY
        ${pid}=    MicroShift Process ID
        Should Not Be Empty    ${pid}
        ${previous}=    Snapshot Config Reload Attempts
    FINALLY
        Remove Drop In MicroShift Config    ${name}
    END
    ${event}    ${events}=    Wait For In-Process Config Reload
    ...    ${pid}    ${previous}    @{fields}    timeout=${timeout}
    RETURN    ${event}    ${events}

Wait For In-Process Config Reload
    [Documentation]    Verify the reload outcome without accepting a MicroShift process restart.
    [Arguments]    ${pid}    ${previous}    @{fields}    ${outcome}=Applied    ${timeout}=90s
    ${event}    ${events}=    Wait For Config Reload    ${previous}    @{fields}    outcome=${outcome}    timeout=${timeout}
    ${current}=    MicroShift Process ID
    Should Be Equal    ${current}    ${pid}    msg=MicroShift restarted during configuration reload
    RETURN    ${event}    ${events}

Get Config Reload Events
    [Documentation]    List MicroShift configuration reload events by name.
    ${command}=    Catenate
    ...    oc get events.events.k8s.io -n kube-system -o yaml
    ...    --field-selector=reportingController=microshift.openshift.io/config-reload
    ${output}=    Run With Kubeconfig    ${command}    timeout=5s
    ${list}=    Yaml Parse    ${output}
    VAR    ${items}=    ${list}[items]
    ${events}=    Evaluate    {e["metadata"]["name"]: e for e in $items}
    RETURN    ${events}

Snapshot Config Reload Attempts
    [Documentation]    Record attempt IDs before a config edit, including attempts still in progress.
    ${events}=    Get Config Reload Events
    ${attempts}=    Evaluate    {name.rsplit(".", 1)[0] for name in $events}
    RETURN    ${attempts}

Wait For Config Reload
    [Documentation]    Wait for a new Applied, Rejected, or Failed event after one config edit.
    ...    Optionally match changed fields. Rejected events don't carry fields, so run edits serially.
    ...    Return the outcome and the event snapshot for tests that also check the attempt's history.
    [Arguments]    ${previous}    @{fields}    ${outcome}=Applied    ${timeout}=90s
    ${expected}=    Evaluate    set($fields)
    ${event}    ${events}=    Wait Until Keyword Succeeds    ${timeout}    1s
    ...    Find Config Reload Outcome    ${previous}    ${expected}
    Should Be Equal    ${event}[reason]    ConfigReload${outcome}
    ...    msg=Expected ${outcome} but got ${event}[reason]: ${event}[note]
    ${type}=    Set Variable If    $outcome == "Applied"    Normal    Warning
    Should Be Equal    ${event}[type]    ${type}
    RETURN    ${event}    ${events}

Find Config Reload Outcome
    [Documentation]    Return a matching terminal event and its snapshot, or retry if none is visible yet.
    [Arguments]    ${previous}    ${expected_fields}
    ${events}=    Get Config Reload Events
    FOR    ${name}    ${event}    IN    &{events}
        ${attempt}    ${phase}=    Evaluate    $name.rsplit(".", 1)
        IF    $attempt in $previous or $phase not in ("applied", "rejected", "failed")    CONTINUE
        IF    $expected_fields and $phase != "rejected"
            ${fields}=    Evaluate
            ...    set($event["note"].partition("; fields: ")[2].partition("; services: ")[0].split(", "))
            IF    $fields != $expected_fields    CONTINUE
        END
        RETURN    ${event}    ${events}
    END
    Fail    No new config reload outcome for fields ${expected_fields}

Save Lvmd Config
    [Documentation]    If an lvmd.yaml file already exists, preserver it
    ${stdout}    ${rc}=    Execute Command
    ...    cat /etc/microshift/lvmd.yaml
    ...    sudo=True    return_rc=True
    IF    ${rc} == 0
        VAR    ${DEFAULT_LVMD_CONFIG}=    ${stdout}    scope=SUITE
    ELSE
        VAR    ${DEFAULT_LVMD_CONFIG}=    ${EMPTY}    scope=SUITE
    END

Extend Lvmd Config
    [Documentation]    Combines the test's device-classes with the remote's lvmd.yaml.
    ${cfg}=    OperatingSystem.Get File    ./assets/storage/lvmd.yaml
    ${lvmd_vg}=    Set Variable If    '${LVMD_VG_OVERRIDE}' != ''    ${LVMD_VG_OVERRIDE}    rhel
    ${templated}=    Replace Variables    ${cfg}
    ${merged_cfg}=    Lvmd Merge    ${DEFAULT_LVMD_CONFIG}    ${templated}
    RETURN    ${merged_cfg}

Restore Lvmd Config
    [Documentation]    Replace the lvmd config file with the original defaults.
    ${len}=    Get Length    ${DEFAULT_LVMD_CONFIG}
    IF    ${len} == 0
        Clear Lvmd Config
    ELSE
        Upload Lvmd Config    ${DEFAULT_LVMD_CONFIG}
    END

Upload Lvmd Config
    [Documentation]    Upload a test's lvmd.yaml file to the MicroShift host
    [Arguments]    ${config_content}
    Upload String To File    ${config_content}    /etc/microshift/lvmd.yaml

Clear Lvmd Config
    [Documentation]    Removes the LVMD configuration as part of restoring test environment
    ${stderr}    ${rc}=    sshLibrary.Execute Command    rm -f /etc/microshift/lvmd.yaml
    ...    sudo=True    return_rc=True    return_stderr=True    return_stdout=False
    Log    ${stderr}
    Should Be Equal As Integers    0    ${rc}

Show Config
    [Documentation]    Run microshift show-config with ${mode}
    [Arguments]    ${mode}
    ${output}    ${rc}=    Execute Command
    ...    microshift show-config --mode ${mode}
    ...    sudo=True    return_rc=True
    Should Be Equal As Integers    0    ${rc}
    ${yaml_data}=    Yaml Parse    ${output}
    RETURN    ${yaml_data}
