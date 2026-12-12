import {Tooltip} from 'argo-ui';
import * as React from 'react';

const assignRef = <T,>(ref: React.Ref<T> | undefined, node: T | null) => {
    if (typeof ref === 'function') {
        ref(node);
    } else if (ref) {
        ref.current = node;
    }
};

/**
 * Wraps argo-ui's Tooltip so hoverable tooltips (interactive=true, WCAG 1.4.13)
 * do not leave Tippy v5's aria-expanded attribute on non-disclosure triggers.
 */
export const NonDisclosureTooltip = ({children, ...props}: React.ComponentProps<typeof Tooltip>) => {
    const child = React.Children.only(children) as React.ReactElement<{ref?: React.Ref<Element>}>;
    const [target, setTarget] = React.useState<Element | null>(null);

    const handleRef = React.useCallback(
        (node: Element | null) => {
            assignRef(child.props.ref, node);
            setTarget(node);
        },
        [child]
    );

    React.useEffect(() => {
        if (!target) {
            return;
        }
        const stripAriaExpanded = () => {
            if (target.hasAttribute('aria-expanded')) {
                target.removeAttribute('aria-expanded');
            }
        };
        stripAriaExpanded();

        if (typeof MutationObserver === 'undefined') {
            return;
        }
        const observer = new MutationObserver(stripAriaExpanded);
        observer.observe(target, {attributes: true, attributeFilter: ['aria-expanded']});
        return () => observer.disconnect();
    }, [target]);

    return <Tooltip {...props}>{React.cloneElement(child, {ref: handleRef})}</Tooltip>;
};
