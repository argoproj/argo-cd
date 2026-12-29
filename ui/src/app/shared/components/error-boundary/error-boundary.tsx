import * as React from 'react';

type ErrorBoundaryProps = React.PropsWithChildren<{message?: string; resetKey?: string}>;

export class ErrorBoundary extends React.Component<ErrorBoundaryProps, {hasError: boolean}> {
    constructor(props: ErrorBoundaryProps) {
        super(props);
        this.state = {hasError: false};
    }

    static getDerivedStateFromError() {
        return {hasError: true};
    }

    componentDidUpdate(prevProps: ErrorBoundaryProps, prevState: {hasError: boolean}) {
        if (prevState.hasError && prevProps.resetKey !== this.props.resetKey) {
            this.setState({hasError: false});
        }
    }

    render() {
        if (this.state.hasError) {
            return <h1>{this.props.message ? this.props.message : 'Something went wrong.'}</h1>;
        }

        return this.props.children;
    }
}
