/**
 * RegisterPage - New user registration
 */

import { useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { useAuth } from '@/context/AuthContext';
import { Button, Input, Card } from '@/components/ui';
import { GoogleSignInButton } from '@/components/GoogleSignInButton';
import styles from './LoginPage.module.css'; // the two pages look the same

export function RegisterPage() {
  const navigate = useNavigate();
  const { register, loginWithGoogle, isAuthenticated } = useAuth();
  
  const [fullName, setFullName] = useState('');
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [confirmPassword, setConfirmPassword] = useState('');
  const [error, setError] = useState('');
  const [isLoading, setIsLoading] = useState(false);

  // Redirect if already logged in
  if (isAuthenticated) {
    navigate('/', { replace: true });
  }

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');

    if (password !== confirmPassword) {
      setError('Passwords do not match');
      return;
    }

    if (password.length < 8) {
      setError('Password must be at least 8 characters');
      return;
    }

    setIsLoading(true);

    try {
      await register({ email, password, full_name: fullName });
      navigate('/', { replace: true });
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Registration failed');
    } finally {
      setIsLoading(false);
    }
  };

  return (
    <div className={styles.container}>
      <Card className={styles.card}>
        <Card.Header className={styles.header}>
          <Card.Title className={styles.title}>Get your seat</Card.Title>
          <Card.Description>
            Create an account to reserve seats. It takes a minute.
          </Card.Description>
        </Card.Header>
        
        <Card.Content className={styles.content}>
          <form onSubmit={handleSubmit} className={styles.form}>
            {error && (
              <div className={styles.error}>
                {error}
              </div>
            )}
            
            <Input
              label="Full Name"
              type="text"
              value={fullName}
              onChange={(e) => setFullName(e.target.value)}
              placeholder="John Doe"
              required
              autoComplete="name"
            />
            
            <Input
              label="Email"
              type="email"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="you@example.com"
              required
              autoComplete="email"
            />
            
            <Input
              label="Password"
              type="password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="••••••••"
              required
              autoComplete="new-password"
              helperText="At least 8 characters"
            />
            
            <Input
              label="Confirm Password"
              type="password"
              value={confirmPassword}
              onChange={(e) => setConfirmPassword(e.target.value)}
              placeholder="••••••••"
              required
              autoComplete="new-password"
            />
            
            <Button 
              type="submit" 
              variant="primary" 
              isLoading={isLoading}
              className={styles.submitButton}
            >
              Create account
            </Button>
          </form>

          <GoogleSignInButton
            text="signup_with"
            onError={setError}
            onCredential={async (credential) => {
              setError('');
              try {
                await loginWithGoogle(credential);
                navigate('/', { replace: true });
              } catch (err) {
                setError(err instanceof Error ? err.message : 'Google sign-in failed');
              }
            }}
          />
        </Card.Content>
        
        <Card.Footer className={styles.footer}>
          <p>
            Already have an account?{' '}
            <Link to="/login" className={styles.link}>
              Log in
            </Link>
          </p>
        </Card.Footer>
      </Card>
    </div>
  );
}
