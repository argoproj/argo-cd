import {FormApi, FormState} from 'argo-ui';
import {useCallback, useEffect, useRef} from 'react';

type Save<T> = (input: T, query: {validate?: boolean}) => Promise<any>;

function serializeValues(values: unknown): string {
    return JSON.stringify(values);
}

export function useAutoSaveForm<T extends {}>(values: T, noReadonlyMode?: boolean, save?: Save<T>, validate?: (values: T) => any, onValidationChange?: (valid: boolean) => void) {
    const formApiRef = useRef<FormApi | null>(null);
    const lastInboundValuesRef = useRef(serializeValues(values));
    // Form.formDidUpdate also runs after programmatic value synchronization and
    // touched/error updates. Track the last inbound or saved value snapshot so
    // only a new user value is propagated to the parent form.
    const lastHandledValuesRef = useRef(serializeValues(values));

    useEffect(() => {
        const valuesString = serializeValues(values);
        // A fresh parent object with unchanged values must not reset a pending edit.
        if (valuesString === lastInboundValuesRef.current) {
            return;
        }

        lastInboundValuesRef.current = valuesString;
        lastHandledValuesRef.current = valuesString;

        if (noReadonlyMode && formApiRef.current && serializeValues(formApiRef.current.values) !== valuesString) {
            formApiRef.current.setAllValues(values);
        }
    }, [values, noReadonlyMode]);

    const reportValidity = noReadonlyMode && save ? onValidationChange : undefined;
    useEffect(() => () => reportValidity?.(true), [reportValidity]);

    const onFormDidUpdate = useCallback(
        async (form: FormState) => {
            if (!noReadonlyMode || !save) {
                return;
            }

            const valuesString = serializeValues(form.values);
            const changed = valuesString !== lastHandledValuesRef.current;
            if (!changed && !reportValidity) {
                return;
            }

            const valid = !Object.values(validate?.(form.values as T) || {}).some(Boolean);
            if (!valid) {
                reportValidity?.(false);
                return;
            }

            if (changed) {
                lastHandledValuesRef.current = valuesString;
                const pendingSave = save(form.values as T, {});
                reportValidity?.(true);
                await pendingSave;
            } else {
                reportValidity?.(true);
            }
        },
        [noReadonlyMode, save, validate, reportValidity]
    );

    return {formApiRef, onFormDidUpdate};
}
